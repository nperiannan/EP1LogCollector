package main

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
)

// Temporal workflow/schedule ID helpers. PlatformServices 25.16 moved every workflow and schedule ID
// the Configuration service starts to one grammar:
//
//	<kind>-<subject>-[<timestamp>-]own<ownerID>-cust<customerID>[-<suffix>]
//
//	deploy-site-CP1-20260720-054850-own1029-cust5-f82a9e        (children: ...-batch-1, ...-child-0)
//	ztf-onboard-JA142040G-00471-20260720-054850-own1029-cust5-2817cb
//	schedule-site-CP1-20260720-054850-own1029-cust5-abc123
//	fetch-device-config-JA142040G-00471-own1029-cust5           (no timestamp/suffix: it is a dedup key)
//
// Older releases used deploy-site-CP1-20260720-054850-usr1007-f82a9e and
// ztf-onboard-<serial>-<ownerID>-<hash>. Everything here accepts both.

// maxAllWorkflows bounds --all-workflows so an unbounded listing cannot start thousands of remote fetches.
const maxAllWorkflows = 200

// defaultAdditionalWorkflowPrefixes are the workflow kinds that never contain the default
// workflowIdKeyword ("batch") and therefore need their own selection pass.
var defaultAdditionalWorkflowPrefixes = []string{
	"cp-reconcile-",
	"fetch-device-config-",
	"uztna-cert-deploy-",
	"auto-deploy-new-onboard-",
	"auto-deploy-reconnect-",
}

var (
	tenantTokenRe      = regexp.MustCompile(`-own(\d+)-cust\d+(?:-|$)`)
	legacyUserTokenRe  = regexp.MustCompile(`-usr(\d+)(?:-|$)`)
	safeQueryValueRe   = regexp.MustCompile(`^[A-Za-z0-9_.:+-]+$`)
	dateOnlyBoundRegex = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// workflowOwnerToken returns the owner ID carried by a labelled token in the ID: "-own<N>-cust<M>"
// (25.16+) or "-usr<N>-" (older deploy IDs). The last token wins, since free-form subjects
// (profile/site names) come before it.
func workflowOwnerToken(id string) (string, bool) {
	for _, re := range []*regexp.Regexp{tenantTokenRe, legacyUserTokenRe} {
		if m := re.FindAllStringSubmatch(id, -1); len(m) > 0 {
			return m[len(m)-1][1], true
		}
	}
	return "", false
}

// workflowIDMatchesOwner reports whether a workflow or schedule ID belongs to ownerID. A labelled
// token must match exactly, so a customer ID or timestamp equal to the owner ID cannot collide.
// Only IDs without any labelled token fall back to the legacy bare "-<ownerID>-" match
// (pre-25.16 ZTF IDs). An empty ownerID matches everything.
func workflowIDMatchesOwner(id, ownerID string) bool {
	ownerID = strings.TrimSpace(ownerID)
	if ownerID == "" {
		return true
	}
	if owner, ok := workflowOwnerToken(id); ok {
		return owner == ownerID
	}
	return strings.Contains(id, "-"+ownerID+"-")
}

func filterIDsByOwner(ids []string, ownerID string) []string {
	var out []string
	for _, id := range ids {
		if workflowIDMatchesOwner(id, ownerID) {
			out = append(out, id)
		}
	}
	return out
}

func anyIDHasOwnerToken(ids []string) bool {
	for _, id := range ids {
		if _, ok := workflowOwnerToken(id); ok {
			return true
		}
	}
	return false
}

type ownerMatchOutcome int

const (
	ownerMatchNone       ownerMatchOutcome = iota // nothing usable: empty listing, or every ID belongs to another owner
	ownerMatchMatched                             // IDs whose embedded owner matches
	ownerMatchUnverified                          // no ID carries an owner token, so ownership cannot be checked; all IDs returned
)

// resolveOwnerFromIDs applies client-side owner matching to an unfiltered, newest-first listing.
// When no ID carries an owner token at all, the listing is returned unchanged as "unverified" so
// callers can keep the pre-filter behaviour (with a warning) instead of silently collecting nothing.
func resolveOwnerFromIDs(ids []string, ownerID string) ([]string, ownerMatchOutcome) {
	if matched := filterIDsByOwner(ids, ownerID); len(matched) > 0 {
		return matched, ownerMatchMatched
	}
	if len(ids) > 0 && !anyIDHasOwnerToken(ids) {
		return ids, ownerMatchUnverified
	}
	return nil, ownerMatchNone
}

func isSafeVisibilityValue(s string) bool {
	return safeQueryValueRe.MatchString(s)
}

// buildTemporalVisibilityQuery builds a `temporal workflow list --query` filter, e.g.
// OwnerId="1029" AND StartTime >= "2026-11-16T00:00:00Z" AND StartTime < "2026-11-17T00:00:00Z".
// Returns "" when there is nothing to filter on.
func buildTemporalVisibilityQuery(ownerID string, start, end time.Time) string {
	var clauses []string
	if ownerID != "" {
		clauses = append(clauses, fmt.Sprintf(`OwnerId="%s"`, ownerID))
	}
	if !start.IsZero() {
		clauses = append(clauses, fmt.Sprintf(`StartTime >= "%s"`, start.UTC().Format(time.RFC3339)))
	}
	if !end.IsZero() {
		clauses = append(clauses, fmt.Sprintf(`StartTime < "%s"`, end.UTC().Format(time.RFC3339)))
	}
	return strings.Join(clauses, " AND ")
}

// buildPrefixVisibilityQuery builds a query for one workflow kind, e.g.
// WorkflowId STARTS_WITH "fetch-device-config-" AND StartTime >= "...". It returns false when the
// prefix cannot be embedded safely, in which case callers fall back to a local prefix match.
func buildPrefixVisibilityQuery(prefix string, start, end time.Time) (string, bool) {
	if !isSafeVisibilityValue(prefix) {
		return "", false
	}
	query := fmt.Sprintf(`WorkflowId STARTS_WITH "%s"`, prefix)
	if dates := buildTemporalVisibilityQuery("", start, end); dates != "" {
		query += " AND " + dates
	}
	return query, true
}

// temporalQueryFlag renders a visibility query as a CLI flag for a command that is wrapped in
// sudo su - -c "...": inner double quotes must be backslash-escaped for the outer shell.
// Callers only pass validated owner IDs and RFC3339 timestamps, so no other escaping is needed.
func temporalQueryFlag(query string) string {
	if query == "" {
		return ""
	}
	return fmt.Sprintf(` --query '%s'`, strings.ReplaceAll(query, `"`, `\"`))
}

// parseWorkflowDateBound parses a startDate/endDate value: YYYY-MM-DD (a UTC calendar day) or
// RFC3339. A date-only end bound includes that whole day, so it is returned as the next midnight
// and used as an exclusive bound.
func parseWorkflowDateBound(value string, isEnd bool) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, nil
	}
	if dateOnlyBoundRegex.MatchString(value) {
		t, err := time.Parse("2006-01-02", value)
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid date %q: %v", value, err)
		}
		if isEnd {
			t = t.AddDate(0, 0, 1)
		}
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid date %q: use YYYY-MM-DD (UTC day) or RFC3339 such as 2026-11-16T08:00:00Z", value)
	}
	return t.UTC(), nil
}

// resolveTemporalDateRange parses both bounds and rejects an empty or inverted range.
func resolveTemporalDateRange(startValue, endValue string) (time.Time, time.Time, error) {
	start, err := parseWorkflowDateBound(startValue, false)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("start date: %v", err)
	}
	end, err := parseWorkflowDateBound(endValue, true)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("end date: %v", err)
	}
	if !start.IsZero() && !end.IsZero() && !start.Before(end) {
		return time.Time{}, time.Time{}, fmt.Errorf("start date %s is not before end date %s", startValue, endValue)
	}
	return start, end, nil
}

func describeDateRange(start, end time.Time) string {
	switch {
	case start.IsZero() && end.IsZero():
		return "any time"
	case end.IsZero():
		return "start >= " + start.Format(time.RFC3339)
	case start.IsZero():
		return "start < " + end.Format(time.RFC3339)
	}
	return fmt.Sprintf("%s <= start < %s", start.Format(time.RFC3339), end.Format(time.RFC3339))
}

func extractAllWorkflowIDs(listOutput string) []string {
	return extractWorkflowIDs(listOutput, "", "", math.MaxInt)
}

func hasAnyPrefix(id string, prefixes []string) bool {
	for _, p := range prefixes {
		if p != "" && strings.HasPrefix(id, p) {
			return true
		}
	}
	return false
}

// selectWorkflowIDs applies the main-pass selection to a newest-first ID list: prefix, keyword
// (case-insensitive substring), then the newest `limit`. allWorkflows ignores the keyword and the
// limit (bounded by maxAllWorkflows) and leaves skipPrefixes to their own collector.
func selectWorkflowIDs(ids []string, prefix, keyword string, limit int, allWorkflows bool, skipPrefixes []string) []string {
	if allWorkflows {
		keyword = ""
		limit = maxAllWorkflows
	}
	lowerKeyword := strings.ToLower(keyword)
	var out []string
	for _, id := range ids {
		if len(out) >= limit {
			break
		}
		if prefix != "" && !strings.HasPrefix(id, prefix) {
			continue
		}
		if lowerKeyword != "" && !strings.Contains(strings.ToLower(id), lowerKeyword) {
			continue
		}
		if allWorkflows && hasAnyPrefix(id, skipPrefixes) {
			continue
		}
		out = append(out, id)
	}
	return out
}

type workflowKindSelection struct {
	Prefix string
	IDs    []string
}

// selectAdditionalWorkflowIDs picks, for each prefix in order, the newest `limit` IDs that have not
// already been collected. Every prefix gets an entry, even an empty one, so callers can report it.
func selectAdditionalWorkflowIDs(ids []string, prefixes []string, alreadyCollected map[string]bool, limit int) []workflowKindSelection {
	taken := make(map[string]bool)
	var out []workflowKindSelection
	for _, prefix := range prefixes {
		sel := workflowKindSelection{Prefix: prefix}
		for _, id := range ids {
			if len(sel.IDs) >= limit {
				break
			}
			if !strings.HasPrefix(id, prefix) || alreadyCollected[id] || taken[id] {
				continue
			}
			taken[id] = true
			sel.IDs = append(sel.IDs, id)
		}
		out = append(out, sel)
	}
	return out
}

// mergeWorkflowIDLists returns primary followed by any IDs from secondary it lacks, keeping order.
func mergeWorkflowIDLists(primary, secondary []string) []string {
	seen := make(map[string]bool, len(primary)+len(secondary))
	out := make([]string, 0, len(primary)+len(secondary))
	for _, list := range [][]string{primary, secondary} {
		for _, id := range list {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

// listingStderrSection formats captured stderr for the listing files written into the archive.
func listingStderrSection(stderr string) string {
	stderr = strings.TrimSpace(stderr)
	if stderr == "" {
		return ""
	}
	return "# stderr:\n" + stderr + "\n"
}

// stderrSuffix formats captured stderr for a one-line log message.
func stderrSuffix(stderr string) string {
	stderr = strings.TrimSpace(stderr)
	if stderr == "" {
		return ""
	}
	return " | stderr: " + truncateText(strings.ReplaceAll(stderr, "\n", " "), 300)
}
