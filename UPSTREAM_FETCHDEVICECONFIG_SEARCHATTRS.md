# Upstream fix: FetchDeviceConfig prefetch starts workflows without tenant search attributes

**Repo:** `xcloud-platform-services` (checked against 25.17.0)
**Service:** `ngxcp/PlatformServices/Configuration`
**File:** `src/configuration/usecase/config_profile_devices_add.go`, `prefetchStagingSnapshotConfigs` (~line 3279)

## Problem

Every other Configuration workflow starter sets the `OwnerId` / `CustomerId` search attributes via
`options.TenantSearchAttributes(ownerID, customerID)`:

| Starter | File | Sets SearchAttributes |
|---|---|---|
| Deploy / AutoDeploy | `infra/temporal/options/deploy_workflow.go` | yes |
| ZTF onboard | `usecase/ztf_onboard_workflow.go:364` | yes |
| CP reconcile | `usecase/cp_reconcile_coordinator.go:305` | yes |
| uZTNA cert deploy | `usecase/uztna_cert_workflow_start.go:68` | yes |
| FetchDeviceConfig (delta view) | `usecase/fetch_device_config_workflow.go:182` | yes |
| **FetchDeviceConfig (retain-to-Staging prefetch)** | `usecase/config_profile_devices_add.go:3279` | **no** |

Runs started by the prefetch path have no `OwnerId` attribute, so any tenant-scoped visibility query
(`OwnerId="<id>"`), whether from the Temporal UI, support tooling or EP1LogCollector, does not
return them.

## Fix

```diff
--- a/ngxcp/PlatformServices/Configuration/src/configuration/usecase/config_profile_devices_add.go
+++ b/ngxcp/PlatformServices/Configuration/src/configuration/usecase/config_profile_devices_add.go
@@ imports
 	localmodels "github.com/extremenetworks-emu/xcloud-platform-services/ngxcp/PlatformServices/Configuration/src/configuration/infra/temporal/models"
+	"github.com/extremenetworks-emu/xcloud-platform-services/ngxcp/PlatformServices/Configuration/src/configuration/infra/temporal/options"
 	"github.com/extremenetworks-emu/xcloud-platform-services/ngxcp/PlatformServices/Configuration/src/configuration/infra/temporal/workflowid"
@@ func (gi *GatewayInteractor) prefetchStagingSnapshotConfigs(
 		workflowOptions := client.StartWorkflowOptions{
 			ID:                       workflowid.FetchDeviceConfig(d.SerialNumber, ownerID, customerID),
 			TaskQueue:                DefaultFetchDeviceConfigWorkflowQueue,
 			WorkflowIDConflictPolicy: enums.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
 			WorkflowExecutionTimeout: fetchDeviceConfigWorkflowTimeout,
+			SearchAttributes:         options.TenantSearchAttributes(ownerID, customerID),
 		}
```

`ownerID` / `customerID` are the `uint32` values from `common_configs.GetTenantInfoFromContext(ctx)`
at the top of the function and are already passed to `workflowid.FetchDeviceConfig`, so no
conversion is needed.

## Caveat: USE_EXISTING

The ID `fetch-device-config-<serial>-own<o>-cust<c>` is a dedup key started with
`WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING`. When a run with that ID is already open, the start
call attaches to the existing run and the new options, including `SearchAttributes`, are
ignored. Until every starter carries the attributes, a run started by the prefetch path stays
untagged even when the delta-view path later attaches to it. After this fix, both paths tag
every new run.

## Suggested test

In the existing prefetch unit test, capture the `StartWorkflowOptions` passed to the mocked
`TemporalClient.ExecuteWorkflow` and assert that
`SearchAttributes[options.SearchAttributeOwnerID] == fmt.Sprint(ownerID)`.

## Collector-side mitigation (EP1LogCollector)

v2.8.3 matches the owner from the `-own<ownerID>-cust` token in the workflow ID only when the
`OwnerId` listing returns no workflows of a kind at all. So if any tagged fetch-device-config runs
exist (for example from the delta-view path), the untagged prefetch runs are still missed. The
follow-up change lists each `additionalWorkflowPrefixes` kind with its own
`WorkflowId STARTS_WITH "<prefix>"` query and always matches the owner on the ID token, which
covers these runs until this upstream fix ships.
