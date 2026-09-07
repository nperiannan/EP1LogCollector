package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestFlowHTMLInputStatusAnnotation builds the deploy-site-fe_5520 workflow and asserts the
// input-status note lands only on the passing step that carries one. Set MOCK_HTML_OUT to also
// write the rendered report for visual review.
//
// Fixture provenance — REAL, captured from a live collection:
//   - both workflow IDs, the activity names, their scheduled IDs, and the skipped activities
//   - the UpdateDeviceDeploymentStatus input payload
//   - the ConsolidateResponses output payload
//
// SYNTHETIC: nothing else is modelled. Activity outputs we have not seen are left EMPTY rather
// than invented, so the render shows exactly what a real run produces — in particular
// ConsolidateResponses carries no status_message, so it must render with NO reason panel.
func TestFlowHTMLInputStatusAnnotation(t *testing.T) {
	out := os.Getenv("MOCK_HTML_OUT")

	updateDeploymentInput := `{
  "customer_id": 18380,
  "deployment_status": "COMPLETED_FAILURE",
  "device_id": "11e62eb2-4109-49ac-9913-0ff6ffbad98b",
  "owner_id": 1177,
  "profile_id": "902c62cd-8db8-43a0-826f-30342076efa8"
}`

	consolidateOutput := `{
  "deployment_id": "deploy-site-fe_5520-20260807-161104-usr1177-022c45",
  "overall_status": "COMPLETED_FAILURE",
  "total_devices": 1,
  "successful_devices": 0,
  "failed_devices": 1,
  "execution_time": 46586996888
}`

	ran := func(sid int, name, input, output string) TemporalFlowStep {
		return TemporalFlowStep{
			ScheduledID: sid, Activity: name, Attempt: 1,
			EventStatus: "EVENT_TYPE_ACTIVITY_TASK_COMPLETED",
			Input:       input, Output: output,
		}
	}
	skipped := func(name string) TemporalFlowStep {
		return TemporalFlowStep{Activity: name, NeverRan: true}
	}

	batch := TemporalWorkflowFlow{
		WorkflowID: "deploy-site-fe_5520-20260807-161104-usr1177-022c45-batch-1",
		Result:     "batch_status=COMPLETED_FAILURE",
		HasResult:  true,
		ResultOK:   false,
		Steps: []TemporalFlowStep{
			ran(11, "GetDeviceType", "", ""),
			ran(17, "BuildFeatureSchemaMap", "", ""),
			ran(23, "GetConfiguration", "", ""),
			ran(29, "ComputeDeviceConfigurationConflict", "", ""),
			ran(35, "PersistDeviceConfigurationConflict", "", ""),
			ran(41, "UpdateDeviceDeploymentStatus", updateDeploymentInput, ""),
			ran(47, "UpdateSiteSummariesForBatch", "", ""),
			skipped("PrepareDeviceRecipe"),
			skipped("ProvisionConfiguration"),
			skipped("UpdateDeviceSummaryIntent"),
		},
	}

	parentStep := ran(20, "ConsolidateResponses", "", consolidateOutput)
	parentStep.Flagged = true
	parentStep.OutputStatus = "COMPLETED_FAILURE"

	parent := TemporalWorkflowFlow{
		WorkflowID: "deploy-site-fe_5520-20260807-161104-usr1177-022c45",
		Result:     "overall_status=COMPLETED_FAILURE",
		HasResult:  true,
		ResultOK:   false,
		Steps:      []TemporalFlowStep{parentStep},
	}

	result := TemporalAnalysisResult{
		Enabled:         true,
		StatusesChecked: 2,
		Flows:           []TemporalWorkflowFlow{parent, batch},
		Issues: []TemporalActivityIssue{{
			WorkflowID: parent.WorkflowID, Activity: "ConsolidateResponses",
			Status: "COMPLETED_FAILURE",
		}},
	}

	enabled := true
	off := false
	cfg := TemporalAnalysisConfig{
		Enabled:          &enabled,
		SuccessStatuses:  []string{"COMPLETED_SUCCESS"},
		HTMLReport:       &enabled,
		HTMLAutoOpen:     &off,
		JiraDefectLookup: JiraDefectLookupConfig{Enabled: &off},
	}

	data := buildFlowHTMLData(result, DeviceTraceAnalysisResult{}, "mock_collection.tar.gz", appVersion, cfg)

	if out != "" {
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeTemporalFlowHTML(out, data); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", out)
	}

	// Assert the annotation landed on the passing step and nowhere else.
	var notes int
	for _, w := range data.Workflows {
		for _, b := range w.Blocks {
			if b.InputStatus == "" {
				continue
			}
			notes++
			if b.Activity != "UpdateDeviceDeploymentStatus" {
				t.Errorf("unexpected input note on %s", b.Activity)
			}
			if b.State != "ok" {
				t.Errorf("input note on non-ok step %s (state=%s)", b.Activity, b.State)
			}
			if b.InputStatusKey != "deployment_status" || b.InputStatus != "COMPLETED_FAILURE" {
				t.Errorf("got %s=%s", b.InputStatusKey, b.InputStatus)
			}
		}
	}
	if notes != 1 {
		t.Errorf("input notes = %d, want 1", notes)
	}
}
