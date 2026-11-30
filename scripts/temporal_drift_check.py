#!/usr/bin/env python3
"""Check config.yaml Temporal collection settings against a PlatformServices source tree.

Run this whenever a new xcloud-platform-services release is picked up. It reports:
  * workflow ID prefixes the service can start that no collector setting lists
    (workflowIdPrefix/workflowIdKeyword, additionalWorkflowPrefixes, ztfOnboardWorkflowCollection);
  * activity names in workflowActivitySets / workflowExpectedActivities that the
    Configuration service no longer registers or invokes (stale names are silently never collected);
  * registered activities not named anywhere in config.yaml (informational - covered only
    where a set uses ALL or no set matches).

Usage:
  scripts/temporal_drift_check.py <path-to-xcloud-platform-services> [--config config.yaml]

Exit status: 0 = no drift, 1 = drift found, other = usage / parse error.
"""
import argparse
import os
import re
import sys

try:
    import yaml
except ImportError:
    sys.exit("PyYAML is required: pip install pyyaml")

CONFIG_SRC = "ngxcp/PlatformServices/Configuration/src/configuration"
WORKFLOWID_GO = "infra/temporal/workflowid/workflowid.go"
MODELS_GO = "infra/temporal/models/deploy_workflow.go"
WORKER_GO = "infra/temporal/worker/worker.go"

# Used by the collector when additionalWorkflowPrefixes is absent (defaultAdditionalWorkflowPrefixes
# in temporal_workflowid.go); keep in sync.
DEFAULT_ADDITIONAL_PREFIXES = [
    "cp-reconcile-",
    "fetch-device-config-",
    "uztna-cert-deploy-",
    "auto-deploy-new-onboard-",
    "auto-deploy-reconnect-",
]

# Kinds that are not collected as workflows by temporalWorkflowCollection.
NON_WORKFLOW_KINDS = {"schedule": "schedule IDs - covered by temporalScheduleCollection"}


def read(root, rel):
    path = os.path.join(root, CONFIG_SRC, rel)
    try:
        with open(path, encoding="utf-8") as f:
            return f.read()
    except OSError as e:
        sys.exit(f"cannot read {path}: {e}")


def upstream_prefixes(root):
    kinds = dict(re.findall(r'\b(Kind\w+)\s+Kind\s*=\s*"([^"]+)"', read(root, WORKFLOWID_GO)))
    if not kinds:
        sys.exit(f"no Kind constants found in {WORKFLOWID_GO} - parser needs updating")
    models = read(root, MODELS_GO)
    deploy_types = re.findall(r'\bDeploymentType\w+\s+DeploymentType\s*=\s*"([^"]+)"', models)
    auto = re.findall(r'\bWorkflowIDPrefixAutoDeploy\w*\s*=\s*"([^"]+)"', models)

    prefixes = {}
    for const, kind in kinds.items():
        if kind == "deploy" and deploy_types:
            # workflowid.Deploy builds deploy-<lower(deploymentType)>-...
            for t in deploy_types:
                prefixes[f"deploy-{t.lower()}-"] = const
        else:
            prefixes[f"{kind}-"] = const
    for p in auto:
        prefixes[f"{p}-"] = "WorkflowIDPrefixAutoDeploy*"
    return prefixes


EXECUTE_ACTIVITY_RE = re.compile(r'ExecuteActivity\(\s*[^,()]+,\s*(?:"(\w+)"|[\w.]*\.(\w+)\b)')


def known_activities(root):
    """Activities this service registers plus those its workflows invoke by name.

    GetConfiguration / ProvisionConfiguration are registered by the collection and orchestration
    workers, so the workflow call sites are the only place they appear in this tree.
    """
    src = read(root, WORKER_GO)
    names = set(re.findall(r'RegisterActivity\(\s*[\w.]*?\.(\w+)\s*\)', src))
    names |= set(re.findall(r'RegisterActivityWithOptions\([^)]*?Name:\s*"(\w+)"', src, re.S))
    if not names:
        sys.exit(f"no RegisterActivity calls found in {WORKER_GO} - parser needs updating")
    base = os.path.join(root, CONFIG_SRC)
    for dirpath, _, files in os.walk(base):
        for fn in files:
            if fn.endswith(".go") and not fn.endswith("_test.go"):
                with open(os.path.join(dirpath, fn), encoding="utf-8", errors="replace") as f:
                    for lit, sel in EXECUTE_ACTIVITY_RE.findall(f.read()):
                        names.add(lit or sel)
    return names


def covered(prefix, tw, ztf):
    """Return the collector setting that lists workflows with this prefix, or None."""
    additional = tw.get("additionalWorkflowPrefixes")
    if additional is None:
        additional = DEFAULT_ADDITIONAL_PREFIXES
    for p in additional:
        if prefix.startswith(p) or p.startswith(prefix):
            return f"additionalWorkflowPrefixes[{p}]"
    if ztf.get("enabled") and ztf.get("workflowIdPrefix") and prefix.startswith(ztf["workflowIdPrefix"]):
        return "ztfOnboardWorkflowCollection"
    # The main pass lists workflowIdPrefix and keeps IDs containing workflowIdKeyword. User deploy
    # roots always fan out to -batch-<n> IDs, so a "batch" keyword still reaches them (and their
    # roots/children via collectDeploymentTree).
    main_prefix = tw.get("workflowIdPrefix") or ""
    keyword = (tw.get("workflowIdKeyword") or "").lower()
    if tw.get("enabled", True) and prefix.startswith(main_prefix) and (
        not keyword or (keyword == "batch" and prefix.startswith("deploy-"))
    ):
        return "main pass (workflowIdPrefix/workflowIdKeyword)"
    return None


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("platform_repo", help="path to the xcloud-platform-services checkout")
    ap.add_argument("--config", default=os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "config.yaml"))
    args = ap.parse_args()

    with open(args.config, encoding="utf-8") as f:
        lc = (yaml.safe_load(f) or {}).get("logCollection") or {}
    tw = lc.get("temporalWorkflowCollection") or {}
    ztf = lc.get("ztfOnboardWorkflowCollection") or {}

    drift = False
    print(f"Upstream: {os.path.abspath(args.platform_repo)}")
    print(f"Config:   {os.path.abspath(args.config)}\n")

    print("== Workflow ID prefixes ==")
    for prefix, source in sorted(upstream_prefixes(args.platform_repo).items()):
        kind = prefix.rstrip("-")
        if kind in NON_WORKFLOW_KINDS:
            print(f"  SKIP     {prefix:<28} {NON_WORKFLOW_KINDS[kind]}")
            continue
        how = covered(prefix, tw, ztf)
        if how:
            print(f"  OK       {prefix:<28} {how}")
        else:
            drift = True
            print(f"  MISSING  {prefix:<28} ({source}) - add to additionalWorkflowPrefixes")

    registered = known_activities(args.platform_repo)
    referenced = {}
    for section in ("workflowActivitySets", "workflowExpectedActivities"):
        for key, acts in (tw.get(section) or {}).items():
            for a in acts or []:
                if str(a).upper() != "ALL":
                    referenced.setdefault(a, []).append(f"{section}.{key}")

    print("\n== Activity names in config.yaml ==")
    stale = sorted(a for a in referenced if a not in registered)
    for a in stale:
        drift = True
        print(f"  STALE    {a:<40} not registered or invoked upstream; used in {', '.join(referenced[a])}")
    if not stale:
        print(f"  OK       all {len(referenced)} named activities exist upstream")

    print("\n== Upstream activities not named in config.yaml (info) ==")
    unnamed = sorted(registered - set(referenced))
    print("  " + (", ".join(unnamed) if unnamed else "none"))

    print("\nRESULT: " + ("DRIFT FOUND" if drift else "no drift"))
    return 1 if drift else 0


if __name__ == "__main__":
    sys.exit(main())
