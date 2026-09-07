package main

// Device trace correlation.
//
// Answers "why did the deployment fail for THIS device serial?" without any AI, by walking the
// collected cluster logs once and joining three facts that are already present in them:
//
//	1. Device serials come from the Device_<timestamp>/ diagnostics files collected off the boxes.
//	2. Every structured cluster log line carries trace.TraceID, and the lines that mention a
//	   serial (or that device's UUID) pin those trace IDs to that device.
//	3. Any error/fatal line sharing one of those trace IDs belongs to that device's request,
//	   even when it is logged by a different service in a different pod.
//
// The innermost error of a trace is the root cause; the outer frames are wrappers that re-log it.

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// DeviceTraceCorrelationConfig controls the serial -> traceID -> root-cause join.
// Pointer/zero fields mean "absent from YAML", so configs written before this block existed keep
// working and simply get the defaults below.
type DeviceTraceCorrelationConfig struct {
	Enabled            *bool    `yaml:"enabled"`
	DeviceDirs         []string `yaml:"deviceDirs"`         // Explicit device-log directories; empty = auto-discover Device_* near the logs
	Serials            []string `yaml:"serials"`            // Explicit serials; empty = read them from the device diagnostics files
	SerialPatterns     []string `yaml:"serialPatterns"`     // Regexes with capture group 1 = serial, matched per line of a diagnostics file
	TraceIDPatterns    []string `yaml:"traceIdPatterns"`    // Regexes with capture group 1 = trace ID
	ProblemLevels      []string `yaml:"problemLevels"`      // Log levels treated as faults
	MaxTracesPerDevice int      `yaml:"maxTracesPerDevice"` // Cap on trace IDs listed per root cause
	MaxSignatures      int      `yaml:"maxSignatures"`      // Cap on distinct root causes reported per device
	MaxChainLines      int      `yaml:"maxChainLines"`      // Cap on lines shown in the representative trace's error chain
	MaxEvents          int      `yaml:"maxEvents"`          // Safety cap on retained fault lines across all traces
}

func (c DeviceTraceCorrelationConfig) isEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

func (c DeviceTraceCorrelationConfig) maxTracesPerDevice() int {
	if c.MaxTracesPerDevice > 0 {
		return c.MaxTracesPerDevice
	}
	return 5
}

func (c DeviceTraceCorrelationConfig) maxSignatures() int {
	if c.MaxSignatures > 0 {
		return c.MaxSignatures
	}
	return 8
}

func (c DeviceTraceCorrelationConfig) maxChainLines() int {
	if c.MaxChainLines > 0 {
		return c.MaxChainLines
	}
	return 12
}

func (c DeviceTraceCorrelationConfig) maxEvents() int {
	if c.MaxEvents > 0 {
		return c.MaxEvents
	}
	return 100000
}

// problemLevelSet returns the levels that count as a fault, lowercased.
func (c DeviceTraceCorrelationConfig) problemLevelSet() map[string]bool {
	set := make(map[string]bool)
	for _, l := range c.ProblemLevels {
		if t := normalizeLogLevel(l); t != "" {
			set[t] = true
		}
	}
	if len(set) == 0 {
		return map[string]bool{"error": true, "fatal": true, "panic": true, "critical": true}
	}
	return set
}

// DeviceTraceEvent is one fault line belonging to a correlated trace.
type DeviceTraceEvent struct {
	Timestamp string
	Level     string
	Service   string
	Source    string // path relative to the analysis base directory
	LineNo    int
	Message   string
	seq       int // read order, used only as a deterministic tie-break
}

// DeviceFaultSignature groups every trace of one device that failed for the same reason.
type DeviceFaultSignature struct {
	RootCause   string // innermost segment of the error, i.e. the actual reason
	FullMessage string // representative raw message, wrappers included
	Level       string
	Occurrences int
	Services    []string
	Sources     []string
	TraceIDs    []string
	FirstSeen   string
	LastSeen    string
	TraceID     string             // representative trace whose chain is shown
	Chain       []DeviceTraceEvent // that trace's fault lines, in order (innermost first)
}

// DeviceTraceReport is the per-serial verdict.
type DeviceTraceReport struct {
	Serial           string
	DeviceName       string
	DeviceIP         string
	DeviceType       string
	DeviceIDs        []string
	TracesFound      int
	TracesWithFaults int
	Signatures       []DeviceFaultSignature
	TemporalIssues   []TemporalActivityIssue
}

// DeviceTraceAnalysisResult is what the report writers consume.
type DeviceTraceAnalysisResult struct {
	Enabled     bool
	DeviceDirs  []string
	Devices     []DeviceTraceReport
	FilesJoined int
	Note        string // why nothing was produced, when that is the case
}

// deviceInventoryEntry is one device read out of a collected diagnostics file.
type deviceInventoryEntry struct {
	Serial string
	Name   string
	IP     string
	Type   string
}

var (
	defaultSerialPatterns = []*regexp.Regexp{
		// VOSS/Fabric Engine "show sys-info":  Serial#            : AR032207Q-40016
		regexp.MustCompile(`(?i)^\s*Serial\s*#\s*:\s*([A-Za-z0-9][A-Za-z0-9._-]{4,})\s*$`),
		// EXOS/Switch Engine "show version":   Serial Number                       AR042205Q-40009
		regexp.MustCompile(`(?i)^\s*Serial\s+Number\s*:?\s+([A-Za-z0-9][A-Za-z0-9._-]{4,})\s*$`),
	}
	defaultTraceIDPatterns = []*regexp.Regexp{
		regexp.MustCompile(`"TraceID"\s*:\s*"([^"]{8,})"`),
		regexp.MustCompile(`(?i)\btrace[_-]?id"?\s*[:=]\s*"?([0-9A-Za-z][0-9A-Za-z._-]{7,})`),
	}

	diagDeviceNameRe = regexp.MustCompile(`(?i)^\s*Device\s+Name\s*:\s*(\S.*?)\s*$`)
	diagDeviceIPRe   = regexp.MustCompile(`(?i)^\s*Device\s+IP\s*:\s*(\S+)\s*$`)
	diagDeviceTypeRe = regexp.MustCompile(`(?i)^\s*Device\s+Type\s*:\s*(\S+)\s*$`)

	jsonLevelRe   = regexp.MustCompile(`"level"\s*:\s*"([A-Za-z]+)"`)
	jsonServiceRe = regexp.MustCompile(`"service"\s*:\s*"([^"]*)"`)
	jsonTimeRe    = regexp.MustCompile(`"@?time(?:stamp)?"\s*:\s*"([^"]*)"`)
	jsonMsgRe     = regexp.MustCompile(`"(?:msg|message)"\s*:\s*"((?:[^"\\]|\\.)*)"`)
	plainLevelRe  = regexp.MustCompile(`(?i)\b(panic|fatal|critical|error|warning|warn)\b`)

	// Matches a device UUID only when it is introduced by a device-ish label, so an unrelated
	// UUID on the same line cannot be mistaken for the device identity.
	deviceUUIDRe = regexp.MustCompile(`(?i)device[_ ]?(?:id)?["'\s:=]+([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})`)
	anyUUIDRe    = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	ipv4Re       = regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)
	goFmtExtraRe = regexp.MustCompile(`%!\([^)]*\)`)
)

// normalizeLogLevel folds the common spellings onto one name.
func normalizeLogLevel(level string) string {
	level = strings.ToLower(strings.TrimSpace(level))
	switch level {
	case "warn":
		return "warning"
	case "err":
		return "error"
	case "crit":
		return "critical"
	}
	return level
}

// logLevelRank orders severities so the worst line in a trace can be picked deterministically.
func logLevelRank(level string) int {
	switch normalizeLogLevel(level) {
	case "panic", "fatal":
		return 5
	case "critical":
		return 4
	case "error":
		return 3
	case "warning":
		return 2
	}
	return 1
}

// unescapeLogMessage turns the JSON-escaped msg fragment back into readable text. It is not a
// full JSON decoder on purpose: the line may be truncated, and a decode failure must not lose
// the message.
func unescapeLogMessage(msg string) string {
	r := strings.NewReplacer(
		`\"`, `"`, `\\`, `\`, `\n`, " ", `\r`, " ", `\t`, " ",
		`\u0026`, "&", `\u003c`, "<", `\u003e`, ">",
	)
	return strings.TrimSpace(strings.Join(strings.Fields(r.Replace(msg)), " "))
}

// compileOrDefault compiles the configured patterns, falling back to the built-ins when none are
// configured. Invalid patterns are skipped with a warning rather than aborting the analysis.
func compileOrDefault(patterns []string, fallback []*regexp.Regexp, label string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			logger.Warn("Invalid %s pattern '%s', skipping: %v", label, p, err)
			continue
		}
		out = append(out, re)
	}
	if len(out) == 0 {
		return fallback
	}
	return out
}

// discoverDeviceDirs finds the Device_<timestamp> folders holding the collected device
// diagnostics. Auto-discovery only ever accepts a directory named Device_*, and only looks at a
// candidate's own Device_* children while walking up a few levels. Accepting arbitrary parent
// directories would mean recursively scanning them for diagnostics files, which reaches the
// drive root and takes minutes.
func discoverDeviceDirs(explicit []string, candidates []string) []string {
	seen := make(map[string]bool)
	var found []string

	add := func(dir string, requireDiagnostics bool) {
		abs, err := filepath.Abs(dir)
		if err != nil {
			abs = dir
		}
		if seen[abs] {
			return
		}
		if info, err := os.Stat(abs); err != nil || !info.IsDir() {
			return
		}
		if requireDiagnostics && !dirHasDiagnostics(abs) {
			return
		}
		seen[abs] = true
		found = append(found, abs)
	}

	for _, dir := range explicit {
		if strings.TrimSpace(dir) != "" {
			add(dir, true)
		}
	}
	if len(found) > 0 {
		return found
	}

	for _, candidate := range candidates {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		dir := candidate
		if info, err := os.Stat(dir); err == nil && !info.IsDir() {
			dir = filepath.Dir(dir)
		}
		for level := 0; level < 4; level++ {
			if strings.HasPrefix(filepath.Base(dir), deviceDirPrefix) {
				add(dir, false)
			}
			matches, _ := filepath.Glob(filepath.Join(dir, deviceDirPrefix+"*"))
			sort.Strings(matches)
			for _, m := range matches {
				add(m, true)
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}

	sort.Strings(found)
	return found
}

// deviceDirPrefix is the folder name the collector writes device diagnostics into.
const deviceDirPrefix = "Device_"

// dirHasDiagnostics reports whether a directory tree contains at least one collected device
// diagnostics file. Depth-limited so an explicitly configured path that turns out to be huge
// cannot stall the analysis.
func dirHasDiagnostics(dir string) bool {
	const maxDepth = 3
	rootDepth := strings.Count(filepath.Clean(dir), string(os.PathSeparator))
	found := false
	filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || found {
			return nil
		}
		if info.IsDir() {
			if strings.Count(filepath.Clean(path), string(os.PathSeparator))-rootDepth >= maxDepth {
				return filepath.SkipDir
			}
			return nil
		}
		name := filepath.Base(path)
		if strings.Contains(name, "_diagnostics_") && strings.HasSuffix(strings.ToLower(name), ".txt") {
			found = true
			return io.EOF
		}
		return nil
	})
	return found
}

// readDeviceInventory extracts serial + identity from every diagnostics file under the given
// device directories.
func readDeviceInventory(deviceDirs []string, serialPatterns []*regexp.Regexp) []deviceInventoryEntry {
	bySerial := make(map[string]deviceInventoryEntry)
	var order []string

	for _, dir := range deviceDirs {
		filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			name := filepath.Base(path)
			if !strings.Contains(name, "_diagnostics_") || !strings.HasSuffix(strings.ToLower(name), ".txt") {
				return nil
			}
			entry, ok := parseDiagnosticsFile(path, serialPatterns)
			if !ok {
				logger.Debug("No serial found in device diagnostics file: %s", name)
				return nil
			}
			if _, exists := bySerial[entry.Serial]; !exists {
				order = append(order, entry.Serial)
			}
			bySerial[entry.Serial] = entry
			return nil
		})
	}

	sort.Strings(order)
	entries := make([]deviceInventoryEntry, 0, len(order))
	for _, s := range order {
		entries = append(entries, bySerial[s])
	}
	return entries
}

// parseDiagnosticsFile pulls the device identity out of one diagnostics report. Only the header
// and the first serial match are used; later command output can repeat serials of other cards.
func parseDiagnosticsFile(path string, serialPatterns []*regexp.Regexp) (deviceInventoryEntry, bool) {
	f, err := os.Open(path)
	if err != nil {
		return deviceInventoryEntry{}, false
	}
	defer f.Close()

	entry := deviceInventoryEntry{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if entry.Name == "" {
			if m := diagDeviceNameRe.FindStringSubmatch(line); m != nil {
				entry.Name = m[1]
				continue
			}
		}
		if entry.IP == "" {
			if m := diagDeviceIPRe.FindStringSubmatch(line); m != nil {
				entry.IP = m[1]
				continue
			}
		}
		if entry.Type == "" {
			if m := diagDeviceTypeRe.FindStringSubmatch(line); m != nil {
				entry.Type = m[1]
				continue
			}
		}
		if entry.Serial == "" {
			for _, re := range serialPatterns {
				if m := re.FindStringSubmatch(line); m != nil {
					entry.Serial = strings.TrimSpace(m[1])
					break
				}
			}
		}
	}
	return entry, entry.Serial != ""
}

// runDeviceTraceCorrelation is the single entry point used by both analysis paths. It locates the
// device-log folders relative to wherever the analysis was pointed, then runs the correlation.
func runDeviceTraceCorrelation(logFiles []string, baseDir string, temporal TemporalAnalysisResult,
	cfg DeviceTraceCorrelationConfig, searchRoots []string) DeviceTraceAnalysisResult {

	if !cfg.isEnabled() {
		logger.Debug("Device trace correlation is disabled")
		return DeviceTraceAnalysisResult{}
	}

	deviceDirs := discoverDeviceDirs(cfg.DeviceDirs, searchRoots)
	if len(deviceDirs) > 0 {
		logger.Info("Correlating device failures using device logs in: %s", strings.Join(deviceDirs, ", "))
	} else {
		logger.Debug("No Device_* diagnostics folder found; falling back to serials named by Temporal")
	}

	result := analyzeDeviceTraces(logFiles, baseDir, deviceDirs, temporal, cfg)
	if result.Note != "" {
		logger.Info("Device trace correlation: %s", result.Note)
		return result
	}
	logger.Info("Device trace correlation: %d device(s), %d with faults, %d root cause(s) identified",
		len(result.Devices), result.devicesWithFaults(), result.totalFaultSignatures())
	return result
}

// traceScanState is the single-pass accumulator over the cluster logs.
type traceScanState struct {
	traceSerials  map[string]map[string]bool // traceID -> serials mentioned on its lines
	traceDeviceID map[string]map[string]bool // traceID -> device UUIDs mentioned on its lines
	serialAlias   map[string]map[string]bool // serial -> device UUIDs seen on the SAME line as it
	traceEvents   map[string][]DeviceTraceEvent
	traceEventKey map[string]map[string]bool // traceID -> seen event fingerprints
	eventCount    int
	seq           int
}

// analyzeDeviceTraces joins collected device serials to cluster-log trace IDs and reports the
// root cause of every fault on those traces. Everything here is exact string/regex matching —
// no heuristics beyond the documented ranking, and no external calls.
func analyzeDeviceTraces(logFiles []string, baseDir string, deviceDirs []string,
	temporal TemporalAnalysisResult, cfg DeviceTraceCorrelationConfig) DeviceTraceAnalysisResult {

	result := DeviceTraceAnalysisResult{Enabled: true, DeviceDirs: deviceDirs}

	serialPatterns := compileOrDefault(cfg.SerialPatterns, defaultSerialPatterns, "device serial")
	tracePatterns := compileOrDefault(cfg.TraceIDPatterns, defaultTraceIDPatterns, "trace ID")
	problemLevels := cfg.problemLevelSet()

	// --- Step 1: what devices are we explaining? ---
	inventory := readDeviceInventory(deviceDirs, serialPatterns)
	for _, s := range cfg.Serials {
		if s = strings.TrimSpace(s); s != "" {
			inventory = append(inventory, deviceInventoryEntry{Serial: s})
		}
	}
	// Serials named by a failed Temporal activity are authoritative even without a device folder.
	for _, issue := range temporal.Issues {
		if issue.DeviceSerial != "" {
			inventory = append(inventory, deviceInventoryEntry{Serial: issue.DeviceSerial})
		}
	}
	inventory = dedupeInventory(inventory)
	if len(inventory) == 0 {
		result.Note = "No device serial numbers were found — nothing to correlate. " +
			"Collect device logs (Device_*/ diagnostics) or set logAnalysis.deviceTraceCorrelation.serials."
		return result
	}

	// Device UUIDs already known from Temporal seed the alias set before any log is read.
	serialAlias := make(map[string]map[string]bool)
	for _, issue := range temporal.Issues {
		if issue.DeviceSerial != "" && issue.DeviceID != "" {
			addToSet(serialAlias, issue.DeviceSerial, issue.DeviceID)
		}
	}

	serials := make([]string, 0, len(inventory))
	for _, d := range inventory {
		serials = append(serials, d.Serial)
	}

	// --- Step 2: one pass over the logs ---
	state := &traceScanState{
		traceSerials:  make(map[string]map[string]bool),
		traceDeviceID: make(map[string]map[string]bool),
		serialAlias:   serialAlias,
		traceEvents:   make(map[string][]DeviceTraceEvent),
		traceEventKey: make(map[string]map[string]bool),
	}
	for _, path := range logFiles {
		if scanLogFileForTraces(path, baseDir, serials, tracePatterns, problemLevels, state, cfg) {
			result.FilesJoined++
		}
	}

	// --- Step 3: attribute traces to devices, directly or through the device UUID ---
	for _, dev := range inventory {
		report := DeviceTraceReport{
			Serial:     dev.Serial,
			DeviceName: dev.Name,
			DeviceIP:   dev.IP,
			DeviceType: dev.Type,
			DeviceIDs:  sortedSet(state.serialAlias[dev.Serial]),
		}
		for _, issue := range temporal.Issues {
			if issue.DeviceSerial == dev.Serial {
				report.TemporalIssues = append(report.TemporalIssues, issue)
			}
		}

		var deviceTraces []string
		for traceID, seen := range state.traceSerials {
			if seen[dev.Serial] {
				deviceTraces = append(deviceTraces, traceID)
			}
		}
		if aliases := state.serialAlias[dev.Serial]; len(aliases) > 0 {
			for traceID, ids := range state.traceDeviceID {
				if state.traceSerials[traceID][dev.Serial] {
					continue // already counted
				}
				for id := range ids {
					if aliases[id] {
						deviceTraces = append(deviceTraces, traceID)
						break
					}
				}
			}
		}
		sort.Strings(deviceTraces)
		report.TracesFound = len(deviceTraces)
		report.Signatures, report.TracesWithFaults = buildFaultSignatures(deviceTraces, state, dev.Serial, cfg)
		result.Devices = append(result.Devices, report)
	}

	sort.SliceStable(result.Devices, func(i, j int) bool {
		return result.Devices[i].Serial < result.Devices[j].Serial
	})
	return result
}

// scanLogFileForTraces reads one file once, recording trace/serial/device-UUID associations and
// every fault line that carries a trace ID. Returns whether the file contributed anything.
func scanLogFileForTraces(path, baseDir string, serials []string, tracePatterns []*regexp.Regexp,
	problemLevels map[string]bool, state *traceScanState, cfg DeviceTraceCorrelationConfig) bool {

	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	relPath, relErr := filepath.Rel(baseDir, path)
	if relErr != nil {
		relPath = path
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 256*1024), 8*1024*1024)
	lineNo := 0
	contributed := false

	for sc.Scan() {
		line := sc.Text()
		lineNo++
		if len(line) < 16 {
			continue
		}

		traceID := ""
		for _, re := range tracePatterns {
			if m := re.FindStringSubmatch(line); m != nil {
				traceID = m[1]
				break
			}
		}
		if traceID == "" {
			continue
		}

		matchedSerial := ""
		for _, s := range serials {
			if strings.Contains(line, s) {
				addToSet(state.traceSerials, traceID, s)
				matchedSerial = s
				contributed = true
			}
		}

		// Device UUIDs let a trace stay attributable on lines that never repeat the serial.
		for _, m := range deviceUUIDRe.FindAllStringSubmatch(line, -1) {
			addToSet(state.traceDeviceID, traceID, strings.ToLower(m[1]))
			if matchedSerial != "" {
				addToSet(state.serialAlias, matchedSerial, strings.ToLower(m[1]))
			}
		}

		if state.eventCount >= cfg.maxEvents() {
			continue
		}
		level, service, timestamp, msg := parseStructuredLogLine(line)
		if !problemLevels[level] {
			continue
		}
		if len(state.traceEvents[traceID]) >= 50 {
			continue // one pathological trace must not crowd out every other
		}
		// The same log line is frequently present more than once - a filtered copy of the pod
		// log next to the raw one, or a previous report quoting it. Same trace + timestamp +
		// text is one event, however many files it was found in.
		fingerprint := timestamp + "|" + level + "|" + msg
		if state.traceEventKey[traceID][fingerprint] {
			continue
		}
		addToSet(state.traceEventKey, traceID, fingerprint)

		state.seq++
		state.eventCount++
		state.traceEvents[traceID] = append(state.traceEvents[traceID], DeviceTraceEvent{
			Timestamp: timestamp,
			Level:     level,
			Service:   service,
			Source:    displaySourcePath(relPath),
			LineNo:    lineNo,
			Message:   msg,
			seq:       state.seq,
		})
		contributed = true
	}
	return contributed
}

// parseStructuredLogLine pulls level/service/timestamp/message out of a log line. JSON fields are
// used when present; otherwise the severity token is only looked for near the start of the line,
// so the word "error" inside an informational message cannot promote it to a fault.
func parseStructuredLogLine(line string) (level, service, timestamp, msg string) {
	if m := jsonLevelRe.FindStringSubmatch(line); m != nil {
		level = normalizeLogLevel(m[1])
	} else {
		head := line
		if len(head) > 120 {
			head = head[:120]
		}
		if m := plainLevelRe.FindStringSubmatch(head); m != nil {
			level = normalizeLogLevel(m[1])
		}
	}
	if m := jsonServiceRe.FindStringSubmatch(line); m != nil {
		service = m[1]
	}
	if m := jsonTimeRe.FindStringSubmatch(line); m != nil {
		timestamp = m[1]
	}
	if m := jsonMsgRe.FindStringSubmatch(line); m != nil {
		msg = unescapeLogMessage(m[1])
	} else {
		msg = strings.TrimSpace(line)
	}
	// Go's fmt appends %!(EXTRA ...) when a log call passes more arguments than the format
	// string uses. It is noise in every report it reaches.
	msg = strings.TrimSpace(goFmtExtraRe.ReplaceAllString(msg, ""))
	const maxMsg = 600
	if len(msg) > maxMsg {
		msg = msg[:maxMsg] + " ..."
	}
	return level, service, timestamp, msg
}

// displaySourcePath keeps report paths readable. Archives are extracted into a temp folder, so a
// path relative to the analysis target can climb out through a long chain of ".." - in that case
// only the trailing segments are shown, which is what identifies the pod log anyway.
func displaySourcePath(rel string) string {
	rel = filepath.ToSlash(rel)
	if !strings.HasPrefix(rel, "../") {
		return rel
	}
	parts := strings.Split(rel, "/")
	const keep = 4
	if len(parts) > keep {
		parts = parts[len(parts)-keep:]
	}
	return ".../" + strings.Join(parts, "/")
}

// rootCausePhrase is the reason shown to the reader: the innermost segment of a wrapped error,
// falling back to the whole message when that segment is empty (a trailing "Reason:" with
// nothing after it) or too short to mean anything.
func rootCausePhrase(msg string) string {
	phrase := strings.TrimSpace(extractDistinctiveErrorPhrase(msg))
	if len(phrase) < 3 {
		return strings.TrimSpace(msg)
	}
	return phrase
}

// buildFaultSignatures reduces a device's traces to distinct root causes.
//
// Ranking inside one trace is deterministic: highest severity wins, then earliest timestamp, then
// read order. That picks the innermost frame, because a callee logs its failure before the caller
// wraps and re-logs it.
func buildFaultSignatures(traceIDs []string, state *traceScanState, serial string,
	cfg DeviceTraceCorrelationConfig) ([]DeviceFaultSignature, int) {

	type accumulator struct {
		sig      DeviceFaultSignature
		services map[string]bool
		sources  map[string]bool
		traces   map[string]bool
		bestRank int
	}
	groups := make(map[string]*accumulator)
	tracesWithFaults := 0

	for _, traceID := range traceIDs {
		events := state.traceEvents[traceID]
		if len(events) == 0 {
			continue
		}
		tracesWithFaults++

		ordered := make([]DeviceTraceEvent, len(events))
		copy(ordered, events)
		sort.SliceStable(ordered, func(i, j int) bool {
			if ordered[i].Timestamp != ordered[j].Timestamp {
				return ordered[i].Timestamp < ordered[j].Timestamp
			}
			return ordered[i].seq < ordered[j].seq
		})

		root := ordered[0]
		rootRank := logLevelRank(root.Level)
		for _, e := range ordered[1:] {
			if logLevelRank(e.Level) > rootRank {
				root, rootRank = e, logLevelRank(e.Level)
			}
		}

		key := normalizeFaultSignature(root.Message, serial)
		acc := groups[key]
		if acc == nil {
			acc = &accumulator{
				services: make(map[string]bool),
				sources:  make(map[string]bool),
				traces:   make(map[string]bool),
			}
			acc.sig.RootCause = rootCausePhrase(root.Message)
			acc.sig.FullMessage = root.Message
			acc.sig.Level = root.Level
			acc.sig.TraceID = traceID
			acc.sig.Chain = ordered
			acc.sig.FirstSeen = root.Timestamp
			acc.sig.LastSeen = root.Timestamp
			acc.bestRank = rootRank
			groups[key] = acc
		}
		acc.sig.Occurrences++
		if rootRank > acc.bestRank {
			acc.bestRank = rootRank
			acc.sig.Level = root.Level
			acc.sig.RootCause = rootCausePhrase(root.Message)
			acc.sig.FullMessage = root.Message
			acc.sig.TraceID = traceID
			acc.sig.Chain = ordered
		}
		if root.Timestamp != "" {
			if acc.sig.FirstSeen == "" || root.Timestamp < acc.sig.FirstSeen {
				acc.sig.FirstSeen = root.Timestamp
			}
			if root.Timestamp > acc.sig.LastSeen {
				acc.sig.LastSeen = root.Timestamp
			}
		}
		acc.traces[traceID] = true
		for _, e := range ordered {
			if e.Service != "" {
				acc.services[e.Service] = true
			}
			acc.sources[e.Source] = true
		}
	}

	signatures := make([]DeviceFaultSignature, 0, len(groups))
	for _, acc := range groups {
		sig := acc.sig
		sig.Services = sortedSet(acc.services)
		sig.Sources = sortedSet(acc.sources)
		sig.TraceIDs = sortedSet(acc.traces)
		if max := cfg.maxTracesPerDevice(); len(sig.TraceIDs) > max {
			sig.TraceIDs = sig.TraceIDs[:max]
		}
		if max := cfg.maxChainLines(); len(sig.Chain) > max {
			sig.Chain = sig.Chain[:max]
		}
		signatures = append(signatures, sig)
	}

	// Worst severity first, then most frequent, then alphabetical so runs are reproducible.
	sort.SliceStable(signatures, func(i, j int) bool {
		ri, rj := logLevelRank(signatures[i].Level), logLevelRank(signatures[j].Level)
		if ri != rj {
			return ri > rj
		}
		if signatures[i].Occurrences != signatures[j].Occurrences {
			return signatures[i].Occurrences > signatures[j].Occurrences
		}
		return signatures[i].RootCause < signatures[j].RootCause
	})
	if max := cfg.maxSignatures(); len(signatures) > max {
		signatures = signatures[:max]
	}
	return signatures, tracesWithFaults
}

// normalizeFaultSignature collapses run-specific detail (UUIDs, IPs, the serial itself, Go's
// %!(EXTRA ...) artifact) so the same failure occurring on many traces groups into one entry.
// HTTP status codes and other numbers are deliberately preserved — they distinguish real faults.
func normalizeFaultSignature(msg, serial string) string {
	s := extractDistinctiveErrorPhrase(msg)
	s = goFmtExtraRe.ReplaceAllString(s, "")
	if serial != "" {
		s = strings.ReplaceAll(s, serial, "<serial>")
	}
	s = anyUUIDRe.ReplaceAllString(s, "<id>")
	s = ipv4Re.ReplaceAllString(s, "<ip>")
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	const maxLen = 240
	if len(s) > maxLen {
		s = s[:maxLen]
	}
	return s
}

func dedupeInventory(entries []deviceInventoryEntry) []deviceInventoryEntry {
	bySerial := make(map[string]deviceInventoryEntry)
	var order []string
	for _, e := range entries {
		e.Serial = strings.TrimSpace(e.Serial)
		if e.Serial == "" {
			continue
		}
		existing, seen := bySerial[e.Serial]
		if !seen {
			order = append(order, e.Serial)
			bySerial[e.Serial] = e
			continue
		}
		// Keep whichever record carries identity details.
		if existing.Name == "" && e.Name != "" {
			existing.Name = e.Name
		}
		if existing.IP == "" && e.IP != "" {
			existing.IP = e.IP
		}
		if existing.Type == "" && e.Type != "" {
			existing.Type = e.Type
		}
		bySerial[e.Serial] = existing
	}
	sort.Strings(order)
	out := make([]deviceInventoryEntry, 0, len(order))
	for _, s := range order {
		out = append(out, bySerial[s])
	}
	return out
}

func addToSet(m map[string]map[string]bool, key, value string) {
	if m[key] == nil {
		m[key] = make(map[string]bool)
	}
	m[key][value] = true
}

func sortedSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// totalFaultSignatures counts every root cause across all devices, for the report header.
func (r DeviceTraceAnalysisResult) totalFaultSignatures() int {
	n := 0
	for _, d := range r.Devices {
		n += len(d.Signatures)
	}
	return n
}

// devicesWithFaults counts how many devices have at least one correlated fault.
func (r DeviceTraceAnalysisResult) devicesWithFaults() int {
	n := 0
	for _, d := range r.Devices {
		if len(d.Signatures) > 0 {
			n++
		}
	}
	return n
}

// writeDeviceTraceSection renders the correlation as report SECTION 0B. ASCII only, matching the
// rest of the report so it survives the Windows console, Jira monospace blocks and plain mail.
func writeDeviceTraceSection(w io.Writer, result DeviceTraceAnalysisResult) {
	fmt.Fprintln(w, strings.Repeat("*", 80))
	fmt.Fprintln(w, "  SECTION 0B: DEVICE FAILURE ROOT CAUSE (SERIAL -> TRACE ID -> ERROR)")
	fmt.Fprintln(w, strings.Repeat("*", 80))
	fmt.Fprintln(w)

	if result.Note != "" {
		fmt.Fprintf(w, "  %s\n\n", result.Note)
		return
	}

	fmt.Fprintln(w, "  How this is derived (no heuristics beyond what is stated):")
	fmt.Fprintln(w, "    1. Device serials are read from the collected Device_*/ diagnostics files.")
	fmt.Fprintln(w, "    2. Cluster log lines naming a serial (or that device's UUID) pin its trace IDs.")
	fmt.Fprintln(w, "    3. Every fault line sharing one of those trace IDs is that device's failure,")
	fmt.Fprintln(w, "       even when logged by another service in another pod.")
	fmt.Fprintln(w, "    4. Within a trace the root cause is the highest-severity, earliest line: the")
	fmt.Fprintln(w, "       callee logs first, the callers only re-wrap it.")
	fmt.Fprintln(w)
	if len(result.DeviceDirs) > 0 {
		fmt.Fprintf(w, "  Device log folders: %s\n", strings.Join(result.DeviceDirs, ", "))
	}
	fmt.Fprintf(w, "  Devices correlated: %d (%d with faults) | Root causes: %d | Log files joined: %d\n",
		len(result.Devices), result.devicesWithFaults(), result.totalFaultSignatures(), result.FilesJoined)
	fmt.Fprintln(w)

	for _, dev := range result.Devices {
		fmt.Fprintf(w, "  DEVICE %s\n", dev.Serial)
		fmt.Fprintln(w, "  "+strings.Repeat("-", 76))
		if dev.DeviceName != "" || dev.DeviceIP != "" || dev.DeviceType != "" {
			fmt.Fprintf(w, "    Name: %s | IP: %s | Type: %s\n", orDash(dev.DeviceName), orDash(dev.DeviceIP), orDash(dev.DeviceType))
		}
		if len(dev.DeviceIDs) > 0 {
			fmt.Fprintf(w, "    Device ID(s): %s\n", strings.Join(dev.DeviceIDs, ", "))
		}
		fmt.Fprintf(w, "    Trace IDs correlated: %d (%d contained faults)\n", dev.TracesFound, dev.TracesWithFaults)

		if len(dev.TemporalIssues) > 0 {
			fmt.Fprintln(w, "    Reported failure(s) from Temporal:")
			for _, issue := range dev.TemporalIssues {
				fmt.Fprintf(w, "      - %s / %s = %s\n", issue.WorkflowID, issue.Activity, issue.Status)
			}
		}
		fmt.Fprintln(w)

		if len(dev.Signatures) == 0 {
			if dev.TracesFound == 0 {
				fmt.Fprintln(w, "    NOT CORRELATED: this serial never appears in the collected cluster logs.")
				fmt.Fprintln(w, "    Widen the collection time window or the message filter, then re-run.")
			} else {
				fmt.Fprintln(w, "    No fault-level log line was found on any of this device's traces.")
			}
			fmt.Fprintln(w)
			continue
		}

		for i, sig := range dev.Signatures {
			fmt.Fprintf(w, "    ROOT CAUSE %d of %d  [%s]  %d occurrence(s)\n",
				i+1, len(dev.Signatures), strings.ToUpper(sig.Level), sig.Occurrences)
			fmt.Fprintf(w, "      Reason:    %s\n", sig.RootCause)
			if sig.FullMessage != sig.RootCause {
				fmt.Fprintf(w, "      Full text: %s\n", sig.FullMessage)
			}
			if len(sig.Services) > 0 {
				fmt.Fprintf(w, "      Service(s): %s\n", strings.Join(sig.Services, ", "))
			}
			if sig.FirstSeen != "" {
				fmt.Fprintf(w, "      Window:    %s -> %s\n", sig.FirstSeen, sig.LastSeen)
			}
			fmt.Fprintf(w, "      Trace ID(s): %s\n", strings.Join(sig.TraceIDs, ", "))
			if len(sig.Chain) > 0 {
				fmt.Fprintf(w, "      Error chain for trace %s (innermost first):\n", sig.TraceID)
				for _, e := range sig.Chain {
					fmt.Fprintf(w, "        [%s] %s (%s)\n", strings.ToUpper(e.Level), e.Message, orDash(e.Service))
					fmt.Fprintf(w, "              at %s:%d\n", e.Source, e.LineNo)
				}
			}
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w, "  "+strings.Repeat("=", 76))
		fmt.Fprintln(w)
	}
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// ---------------------------------------------------------------------------
// HTML view model - rendered as the "DEVICE ROOT CAUSE" tab of the flow report.
// ---------------------------------------------------------------------------

type deviceHTMLChainStep struct {
	Level      string
	LevelClass string
	Message    string
	Service    string
	Source     string
	LineNo     int
}

type deviceHTMLCause struct {
	Level       string
	LevelClass  string
	Occurrences int
	Reason      string
	FullMessage string
	Services    string
	Window      string
	TraceID     string
	TraceIDs    []string
	Chain       []deviceHTMLChainStep

	Defects        []JiraDefectMatch
	DefectsChecked bool
	DefectsExact   bool
	DefectsFailed  bool
	DefectQuery    string
}

type deviceHTMLDevice struct {
	Serial           string
	Name             string
	IP               string
	Type             string
	DeviceIDs        []string
	TracesFound      int
	TracesWithFaults int
	TemporalFailures []string
	Causes           []deviceHTMLCause
	OK               bool
	EmptyNote        string
}

// levelClass maps a log level onto the report's fail/warn/ok colour buckets.
func levelClass(level string) string {
	switch normalizeLogLevel(level) {
	case "panic", "fatal", "critical", "error":
		return "fail"
	case "warning":
		return "warn"
	}
	return "ok"
}

// buildDeviceHTMLData converts the correlation result into the HTML view model, including the
// same JIRA known-defect lookup the workflow tab performs on its fault reasons.
func buildDeviceHTMLData(result DeviceTraceAnalysisResult, taCfg TemporalAnalysisConfig) []deviceHTMLDevice {
	devices := make([]deviceHTMLDevice, 0, len(result.Devices))
	for _, dev := range result.Devices {
		view := deviceHTMLDevice{
			Serial:           dev.Serial,
			Name:             orDash(dev.DeviceName),
			IP:               orDash(dev.DeviceIP),
			Type:             orDash(dev.DeviceType),
			DeviceIDs:        dev.DeviceIDs,
			TracesFound:      dev.TracesFound,
			TracesWithFaults: dev.TracesWithFaults,
			OK:               len(dev.Signatures) == 0,
		}
		for _, issue := range dev.TemporalIssues {
			view.TemporalFailures = append(view.TemporalFailures,
				fmt.Sprintf("%s / %s = %s", issue.WorkflowID, issue.Activity, issue.Status))
		}
		if len(dev.Signatures) == 0 {
			if dev.TracesFound == 0 {
				view.EmptyNote = "NOT CORRELATED - this serial never appears in the collected cluster logs. " +
					"Widen the collection time window or the message filter, then re-run."
			} else {
				view.EmptyNote = "No fault-level log line was found on any of this device's traces."
			}
		}

		for _, sig := range dev.Signatures {
			cause := deviceHTMLCause{
				Level:       strings.ToUpper(sig.Level),
				LevelClass:  levelClass(sig.Level),
				Occurrences: sig.Occurrences,
				Reason:      sig.RootCause,
				Services:    strings.Join(sig.Services, ", "),
				TraceID:     sig.TraceID,
				TraceIDs:    sig.TraceIDs,
			}
			if sig.FullMessage != sig.RootCause {
				cause.FullMessage = sig.FullMessage
			}
			if sig.FirstSeen != "" {
				cause.Window = sig.FirstSeen + "  ->  " + sig.LastSeen
			}
			for _, e := range sig.Chain {
				cause.Chain = append(cause.Chain, deviceHTMLChainStep{
					Level:      strings.ToUpper(e.Level),
					LevelClass: levelClass(e.Level),
					Message:    e.Message,
					Service:    orDash(e.Service),
					Source:     e.Source,
					LineNo:     e.LineNo,
				})
			}
			if cause.Reason != "" {
				cause.DefectsChecked = taCfg.JiraDefectLookup.isEnabled()
				lookup := findExistingJiraDefects(globalJiraConfig, taCfg.JiraDefectLookup, cause.Reason)
				cause.Defects = lookup.Matches
				cause.DefectsExact = lookup.Exact
				cause.DefectsFailed = lookup.Failed
				cause.DefectQuery = lookup.Query
			}
			view.Causes = append(view.Causes, cause)
		}
		devices = append(devices, view)
	}
	return devices
}
