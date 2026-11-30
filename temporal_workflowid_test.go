package main

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestWorkflowIDMatchesOwner(t *testing.T) {
	cases := []struct {
		name  string
		id    string
		owner string
		want  bool
	}{
		{"25.16 ZTF id (the reported bug)", "ztf-onboard-JA142040G-00471-20260720-054850-own1029-cust5-2817cb", "1029", true},
		{"25.16 ZTF id, other owner", "ztf-onboard-JA142040G-00471-20260720-054850-own1030-cust5-2817cb", "1029", false},
		{"25.16 deploy batch child", "deploy-site-CP1-20260720-054850-own1029-cust5-f82a9e-batch-1", "1029", true},
		{"25.16 schedule id", "schedule-site-CP1-20260720-054850-own1029-cust5-abc123", "1029", true},
		{"fetch-device-config ends with the token", "fetch-device-config-JA142040G-00471-own1029-cust5", "1029", true},
		{"customer id equal to owner id must not match", "deploy-site-CP1-20260720-054850-own5-cust1029-f82a9e", "1029", false},
		{"timestamp equal to owner id must not match", "deploy-site-CP1-20260720-054850-own1029-cust5-f82a9e", "054850", false},
		{"legacy ZTF id", "ztf-onboard-JA142040G-00471-1029-2817cb", "1029", true},
		{"legacy ZTF id, other owner", "ztf-onboard-JA142040G-00471-1030-2817cb", "1029", false},
		{"legacy deploy usr token", "deploy-site-fe_5520-20260807-161104-usr1177-022c45", "1177", true},
		{"legacy deploy usr token, other owner", "deploy-site-fe_5520-20260807-161104-usr1177-022c45", "1029", false},
		{"empty owner matches everything", "anything", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := workflowIDMatchesOwner(tc.id, tc.owner); got != tc.want {
				t.Errorf("workflowIDMatchesOwner(%q, %q) = %v, want %v", tc.id, tc.owner, got, tc.want)
			}
		})
	}
}

func TestResolveOwnerFromIDs(t *testing.T) {
	mine := "deploy-site-CP1-20260720-054850-own1029-cust5-a-batch-1"
	other := "deploy-site-CP1-20260720-054850-own2000-cust5-b-batch-1"
	tokenless := "cp-reconcile-something-20260720"

	ids, outcome := resolveOwnerFromIDs([]string{other, mine}, "1029")
	if outcome != ownerMatchMatched || !reflect.DeepEqual(ids, []string{mine}) {
		t.Errorf("matched: got %v %v", outcome, ids)
	}

	// Only other owners' IDs: collecting nothing is correct.
	if ids, outcome = resolveOwnerFromIDs([]string{other}, "1029"); outcome != ownerMatchNone || ids != nil {
		t.Errorf("other owners only: got %v %v", outcome, ids)
	}

	// No ID carries a token: ownership is unknowable, keep the listing (schedule risk A).
	if ids, outcome = resolveOwnerFromIDs([]string{tokenless}, "1029"); outcome != ownerMatchUnverified || len(ids) != 1 {
		t.Errorf("tokenless: got %v %v", outcome, ids)
	}

	if _, outcome = resolveOwnerFromIDs(nil, "1029"); outcome != ownerMatchNone {
		t.Errorf("empty listing: got %v", outcome)
	}
}

func TestScheduleOwnerFilterKeepsNewestFirst(t *testing.T) {
	listing := `ScheduleId                                                   WorkflowType
schedule-site-A-20260720-054850-own2000-cust5-aaa111         DeploySite
schedule-site-B-20260720-054850-own1029-cust5-bbb222         DeploySite
schedule-site-C-20260719-054850-own1029-cust5-ccc333         DeploySite
schedule-site-D-20260718-054850-own1029-cust5-ddd444         DeploySite`
	all := extractScheduleIDs(listing, 1<<30)
	ids, outcome := resolveOwnerFromIDs(all, "1029")
	if outcome != ownerMatchMatched {
		t.Fatalf("outcome = %v", outcome)
	}
	want := []string{
		"schedule-site-B-20260720-054850-own1029-cust5-bbb222",
		"schedule-site-C-20260719-054850-own1029-cust5-ccc333",
		"schedule-site-D-20260718-054850-own1029-cust5-ddd444",
	}
	if !reflect.DeepEqual(ids, want) {
		t.Errorf("got %v, want %v", ids, want)
	}
}

func TestSerialFilterOnNewFormatIDs(t *testing.T) {
	ids := []string{
		"ztf-onboard-JA142040G-00471-20260720-054850-own1029-cust5-2817cb",
		"ztf-onboard-JA142041A-00500-20260720-054850-own1029-cust5-3817cb",
	}
	got := filterWorkflowIDsBySerialNumbers(ids, []string{"ja142040g-00471"})
	if !reflect.DeepEqual(got, ids[:1]) {
		t.Errorf("got %v", got)
	}
}

func TestWorkflowDateRange(t *testing.T) {
	start, end, err := resolveTemporalDateRange("2026-11-16", "2026-11-16")
	if err != nil {
		t.Fatal(err)
	}
	if !start.Equal(time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)) || !end.Equal(time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("date-only range should cover the whole UTC day: %v .. %v", start, end)
	}

	start, _, err = resolveTemporalDateRange("2026-11-16T10:00:00+05:30", "")
	if err != nil || !start.Equal(time.Date(2026, 11, 16, 4, 30, 0, 0, time.UTC)) {
		t.Errorf("RFC3339 with offset: %v %v", start, err)
	}

	for _, bad := range [][2]string{{"16-11-2026", ""}, {"", "yesterday"}, {"2026-11-17", "2026-11-16"}} {
		if _, _, err := resolveTemporalDateRange(bad[0], bad[1]); err == nil {
			t.Errorf("expected error for %v", bad)
		}
	}
}

func TestBuildTemporalVisibilityQuery(t *testing.T) {
	start := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 1)
	got := buildTemporalVisibilityQuery("1029", start, end)
	want := `OwnerId="1029" AND StartTime >= "2026-11-16T00:00:00Z" AND StartTime < "2026-11-17T00:00:00Z"`
	if got != want {
		t.Errorf("query = %s", got)
	}
	if flag := temporalQueryFlag(got); !strings.HasPrefix(flag, ` --query 'OwnerId=\"1029\" AND`) {
		t.Errorf("flag = %s", flag)
	}
	if buildTemporalVisibilityQuery("", time.Time{}, time.Time{}) != "" || temporalQueryFlag("") != "" {
		t.Error("no filters must produce no --query flag")
	}
	if isSafeVisibilityValue(`1029" OR OwnerId="1`) {
		t.Error("quotes must not be accepted as a query value")
	}
}

func TestSelectWorkflowIDs(t *testing.T) {
	ids := []string{
		"deploy-site-X-own1-cust1-a",
		"deploy-site-X-own1-cust1-a-batch-1",
		"ztf-onboard-S1-own1-cust1-b",
		"deploy-site-Y-own1-cust1-c-batch-1",
		"cp-reconcile-Z-own1-cust1-d",
	}
	got := selectWorkflowIDs(ids, "", "batch", 1, false, nil)
	if !reflect.DeepEqual(got, []string{"deploy-site-X-own1-cust1-a-batch-1"}) {
		t.Errorf("keyword+limit: %v", got)
	}
	// --all-workflows ignores keyword and limit and leaves ZTF to its own collector.
	got = selectWorkflowIDs(ids, "", "batch", 1, true, []string{"ztf-onboard-"})
	if len(got) != 4 || got[2] != "deploy-site-Y-own1-cust1-c-batch-1" {
		t.Errorf("all workflows: %v", got)
	}
}

func TestSelectAdditionalWorkflowIDs(t *testing.T) {
	ids := []string{
		"cp-reconcile-A-own1-cust1-1",
		"fetch-device-config-S1-own1-cust1",
		"cp-reconcile-B-own1-cust1-2",
		"cp-reconcile-C-own1-cust1-3",
	}
	already := map[string]bool{"cp-reconcile-A-own1-cust1-1": true}
	got := selectAdditionalWorkflowIDs(ids, []string{"cp-reconcile-", "uztna-cert-deploy-", "fetch-device-config-"}, already, 2)
	want := []workflowKindSelection{
		{Prefix: "cp-reconcile-", IDs: []string{"cp-reconcile-B-own1-cust1-2", "cp-reconcile-C-own1-cust1-3"}},
		{Prefix: "uztna-cert-deploy-"},
		{Prefix: "fetch-device-config-", IDs: []string{"fetch-device-config-S1-own1-cust1"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestAdditionalWorkflowPrefixesConfig(t *testing.T) {
	var absent, disabled TemporalWorkflowCollectionConfig
	if err := yaml.Unmarshal([]byte("enabled: true\n"), &absent); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(absent.additionalPrefixes(), defaultAdditionalWorkflowPrefixes) {
		t.Errorf("older config files (key absent) must get the defaults: %v", absent.additionalPrefixes())
	}
	if !absent.fallbackEnabled() {
		t.Error("fallbackToUnfilteredListing must default to true")
	}
	if err := yaml.Unmarshal([]byte("additionalWorkflowPrefixes: []\nfallbackToUnfilteredListing: false\n"), &disabled); err != nil {
		t.Fatal(err)
	}
	if len(disabled.additionalPrefixes()) != 0 || disabled.fallbackEnabled() {
		t.Errorf("explicit [] / false must disable: %v %v", disabled.additionalPrefixes(), disabled.fallbackEnabled())
	}
}

func TestWorkflowKindLabelNewKinds(t *testing.T) {
	cases := map[string]string{
		"auto-deploy-new-onboard-S1-20260720-054850-own1-cust1-a": "auto-deploy-new-onboard",
		"auto-deploy-reconnect-S1-20260720-054850-own1-cust1-a":   "auto-deploy-reconnect",
		"deploy-profile-P1-20260720-054850-own1-cust1-a":          "deploy-profile",
		"deploy-site-CP1-20260720-054850-own1-cust1-a-batch-1":    "deploy-site",
		"fetch-device-config-S1-own1-cust1":                       "fetch-device-config",
		"unknown-kind-x":                                          "unknown",
	}
	for id, want := range cases {
		if got := workflowKindLabel(id); got != want {
			t.Errorf("workflowKindLabel(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestBuildPrefixVisibilityQuery(t *testing.T) {
	start := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		prefix     string
		start, end time.Time
		want       string
		ok         bool
	}{
		{"prefix only", "fetch-device-config-", time.Time{}, time.Time{}, `WorkflowId STARTS_WITH "fetch-device-config-"`, true},
		{"prefix with date range", "ztf-onboard-", start, end,
			`WorkflowId STARTS_WITH "ztf-onboard-" AND StartTime >= "2026-11-16T00:00:00Z" AND StartTime < "2026-11-17T00:00:00Z"`, true},
		{"quote rejected", `cp-"x`, time.Time{}, time.Time{}, "", false},
		{"space rejected", "cp reconcile", time.Time{}, time.Time{}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := buildPrefixVisibilityQuery(tt.prefix, tt.start, tt.end)
			if got != tt.want || ok != tt.ok {
				t.Errorf("buildPrefixVisibilityQuery(%q) = %q, %v; want %q, %v", tt.prefix, got, ok, tt.want, tt.ok)
			}
		})
	}
}

const testDeployRoot = "deploy-site-CP1-20260720-054850-own1029-cust5-ab12cd"

func TestDeploymentRootAndRole(t *testing.T) {
	cases := []struct{ id, root, role string }{
		{testDeployRoot, testDeployRoot, "root"},
		{testDeployRoot + "-batch-3", testDeployRoot, "batch"},
		{testDeployRoot + "-child-2", testDeployRoot, "child"},
		{testDeployRoot + "-child-2-batch-10", testDeployRoot, "batch"},
		{"fetch-device-config-SB042317G-00200-own1029-cust5", "fetch-device-config-SB042317G-00200-own1029-cust5", "root"},
	}
	for _, c := range cases {
		if got := deploymentRootID(c.id); got != c.root {
			t.Errorf("deploymentRootID(%q) = %q, want %q", c.id, got, c.root)
		}
		if got := workflowRole(c.id); got != c.role {
			t.Errorf("workflowRole(%q) = %q, want %q", c.id, got, c.role)
		}
	}
}

func TestIsDeploymentTreeMember(t *testing.T) {
	cases := []struct {
		id   string
		want bool
	}{
		{testDeployRoot, true},
		{testDeployRoot + "-child-1-batch-2", true},
		{testDeployRoot + "-retry", false},         // not a child/batch suffix
		{testDeployRoot + "-batch-1-retry", false}, // role segment not trailing
		{"deploy-site-CP1-20260720-054850-own1029-cust5-ab12cdX-batch-1", false},
	}
	for _, c := range cases {
		if got := isDeploymentTreeMember(testDeployRoot, c.id); got != c.want {
			t.Errorf("isDeploymentTreeMember(%q) = %v, want %v", c.id, got, c.want)
		}
	}
}

func TestSelectDeploymentRootsAndOrder(t *testing.T) {
	other := "deploy-device-SER1-20260720-060000-own1029-cust5-ff00ee"
	ids := []string{
		testDeployRoot + "-batch-10",
		other + "-batch-1",
		testDeployRoot + "-batch-2",
		"deploy-profile-P1-20260719-000000-own1029-cust5-000000-batch-1",
	}
	if got, want := selectDeploymentRoots(ids, 2), []string{testDeployRoot, other}; !reflect.DeepEqual(got, want) {
		t.Errorf("selectDeploymentRoots = %v, want %v", got, want)
	}
	tree := orderDeploymentTree(testDeployRoot, []string{
		testDeployRoot + "-batch-10",
		testDeployRoot + "-child-1-batch-1",
		testDeployRoot + "-batch-2",
		testDeployRoot,
		testDeployRoot + "-batch-2", // duplicate
		other + "-batch-1",
		testDeployRoot + "-child-1",
	})
	want := []string{
		testDeployRoot,
		testDeployRoot + "-batch-2",
		testDeployRoot + "-batch-10",
		testDeployRoot + "-child-1",
		testDeployRoot + "-child-1-batch-1",
	}
	if !reflect.DeepEqual(tree, want) {
		t.Errorf("orderDeploymentTree =\n%v\nwant\n%v", tree, want)
	}
}

func TestSelectAdditionalDeploymentTrees(t *testing.T) {
	a := "auto-deploy-new-onboard-SER1-20260720-054850-own1029-cust5-aaaaaa"
	b := "auto-deploy-new-onboard-SER2-20260719-054850-own1029-cust5-bbbbbb"
	ids := []string{a + "-batch-2", b + "-batch-1", a, a + "-batch-1", "cp-reconcile-x", "cp-reconcile-y"}
	prefixes := []string{"auto-deploy-new-onboard-", "cp-reconcile-"}
	skip := map[string]bool{"cp-reconcile-x": true}

	got := selectAdditionalDeploymentTrees(ids, prefixes, skip, 1)
	want := []workflowKindSelection{
		{Prefix: "auto-deploy-new-onboard-", IDs: []string{a, a + "-batch-1", a + "-batch-2"}},
		{Prefix: "cp-reconcile-", IDs: []string{"cp-reconcile-y"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("selectAdditionalDeploymentTrees =\n%v\nwant\n%v", got, want)
	}
	// Kinds without trees select exactly what selectAdditionalWorkflowIDs does.
	if got, want := selectAdditionalDeploymentTrees(ids, []string{"cp-reconcile-"}, nil, 2), selectAdditionalWorkflowIDs(ids, []string{"cp-reconcile-"}, nil, 2); !reflect.DeepEqual(got, want) {
		t.Errorf("cp-reconcile selection = %v, want %v", got, want)
	}
}

func TestCollectDeploymentTreeDefault(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want bool
	}{
		{"enabled: true", true},
		{"collectDeploymentTree: true", true},
		{"collectDeploymentTree: false", false},
	} {
		var c TemporalWorkflowCollectionConfig
		if err := yaml.Unmarshal([]byte(tc.yaml), &c); err != nil {
			t.Fatal(err)
		}
		if got := c.deploymentTreeEnabled(); got != tc.want {
			t.Errorf("%q: deploymentTreeEnabled() = %v, want %v", tc.yaml, got, tc.want)
		}
	}
}
func TestResolveExpectedActivities(t *testing.T) {
	sets := map[string][]string{
		"deploy-":           {"Generic"},
		"deploy-site":       {"SiteAny"},
		"deploy-site#batch": {"SiteBatch"},
	}
	cases := []struct{ id, key string }{
		{testDeployRoot + "-batch-1", "deploy-site#batch"}, // role-qualified beats unqualified
		{testDeployRoot, "deploy-site"},                    // longest unqualified prefix
		{"deploy-device-SER1-own1-cust1-aaaaaa-batch-1", "deploy-"},
		{"cp-reconcile-task1", ""},
	}
	for _, c := range cases {
		if _, key := resolveExpectedActivities(c.id, sets); key != c.key {
			t.Errorf("resolveExpectedActivities(%q) key = %q, want %q", c.id, key, c.key)
		}
	}
}
