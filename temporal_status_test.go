package main

import "testing"

func TestExtractActivityStatusFailures(t *testing.T) {
	success := map[string]bool{"completed_success": true}

	cases := []struct {
		name        string
		payload     string
		wantIssues  int
		wantChecked int
		wantStatus  string
	}{
		{
			name: "ConsolidateResponses real output - overall_status failure (the reported bug)",
			payload: `{
  "deployment_id": "deploy-site-fe_5520-20260807-161104-usr1177-022c45",
  "overall_status": "COMPLETED_FAILURE",
  "total_devices": 1,
  "successful_devices": 0,
  "failed_devices": 1,
  "execution_time": 46586996888
}`,
			wantIssues: 1, wantChecked: 1, wantStatus: "COMPLETED_FAILURE",
		},
		{
			name:       "plain status success still passes",
			payload:    `{"status":"COMPLETED_SUCCESS"}`,
			wantIssues: 0, wantChecked: 1,
		},
		{
			name:       "plain status failure still flagged (regression)",
			payload:    `{"status":"COMPLETED_FAILURE","status_message":"boom"}`,
			wantIssues: 1, wantChecked: 1, wantStatus: "COMPLETED_FAILURE",
		},
		{
			name:       "overall_status success passes",
			payload:    `{"overall_status":"COMPLETED_SUCCESS"}`,
			wantIssues: 0, wantChecked: 1,
		},
		{
			name: "NESTED status must NOT be inspected - 700KB config guard",
			payload: `{"device_config":{"port_status":"down","admin_status":"up"},
			           "recipe":{"status":"FAILED"}}`,
			wantIssues: 0, wantChecked: 0,
		},
		{
			name:       "non-string status ignored",
			payload:    `{"status":123,"overall_status":null}`,
			wantIssues: 0, wantChecked: 0,
		},
		{
			name:       "empty status ignored",
			payload:    `{"status":"   "}`,
			wantIssues: 0, wantChecked: 0,
		},
		{
			name:       "two failing keys report once but count both",
			payload:    `{"status":"COMPLETED_FAILURE","overall_status":"COMPLETED_FAILURE"}`,
			wantIssues: 1, wantChecked: 2,
		},
		{
			name:       "mixed: overall fails, status ok - still one issue, both counted",
			payload:    `{"status":"COMPLETED_SUCCESS","overall_status":"COMPLETED_FAILURE"}`,
			wantIssues: 1, wantChecked: 2, wantStatus: "COMPLETED_FAILURE",
		},
		{
			name:       "no status-like key at all",
			payload:    `{"deployment_id":"abc","total_devices":3}`,
			wantIssues: 0, wantChecked: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issues, checked := extractActivityStatusFailures(tc.payload, success)
			if len(issues) != tc.wantIssues {
				t.Errorf("issues = %d, want %d (%+v)", len(issues), tc.wantIssues, issues)
			}
			if checked != tc.wantChecked {
				t.Errorf("statusesChecked = %d, want %d", checked, tc.wantChecked)
			}
			if tc.wantStatus != "" && len(issues) > 0 && issues[0].Status != tc.wantStatus {
				t.Errorf("Status = %q, want %q", issues[0].Status, tc.wantStatus)
			}
		})
	}
}

// The reported UpdateDeviceDeploymentStatus payload is an INPUT. Inputs are never scanned,
// but assert the payload itself would be judged a failure so the distinction is deliberate
// and not an accident of parsing.
func TestUpdateDeviceDeploymentStatusInputPayload(t *testing.T) {
	success := map[string]bool{"completed_success": true}
	input := `{
  "customer_id": 18380,
  "deployment_status": "COMPLETED_FAILURE",
  "device_id": "11e62eb2-4109-49ac-9913-0ff6ffbad98b",
  "owner_id": 1177,
  "profile_id": "902c62cd-8db8-43a0-826f-30342076efa8"
}`
	issues, checked := extractActivityStatusFailures(input, success)
	if checked != 1 || len(issues) != 1 {
		t.Fatalf("payload should read as one failing status; got issues=%d checked=%d", len(issues), checked)
	}
	if issues[0].DeviceID != "11e62eb2-4109-49ac-9913-0ff6ffbad98b" {
		t.Errorf("DeviceID = %q", issues[0].DeviceID)
	}
}
