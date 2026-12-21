SHELL := /bin/bash

GO ?= go
PYTHON ?= python3
E2E_PYTHON ?= uv run --no-project --with-requirements $(CURDIR)/../e2e/requirements.txt python

LABCONTAINERS_LABD ?= labd
LABCONTAINERS_VM_IMAGE ?= labcontainers/vm-ubuntu:noble
LABCONTAINERS_WINDOWS_IMAGE ?= labcontainers/windows-server-2022:latest
LABCONTAINERS_STATE_DIR ?= $(CURDIR)/.state/multinode
LABCONTAINERS_MEDIA_DIR ?= $(CURDIR)/.state/media
LABCONTAINERS_LONGHORN_MEDIA ?= $(LABCONTAINERS_MEDIA_DIR)/longhorn-media.iso
LONGHORN_REPOS_ROOT ?= $(abspath $(CURDIR)/../..)

export GOWORK := off

.PHONY: exec test-contracts media provision test-clock test-windows-unit test-windows-unit-red test-robot test-pytest test-windows-extended test-strict-local-drain test-upgrade qualify-all clean-session

test-contracts:
	$(GO) test -v -run '^Test(LabcontainersTopologyIsolation|ManifestLinuxControlPlanePinning|CSIProxyHostProcessDropInEntrypoint|WindowsManagerFirewallReconciliation|DynamicDriverAndNodeControllerMixedOSSafety|WindowsCSIKubeletRootFromEnv|RenderWindowsV1ManifestUsesK0sKubeletRoot|ControlPlaneIsolatedFromLonghornWorkers|RobotRunsGracefullyInOwnReportDir|HelmExtractionUsesContainerdImageName|StrictLocalDrainScript|RenderWindowsV1ManifestUsesMediaImages|WindowsNodeClusterDNSRule|RustFSBackupstoreEndpointResolvesOnWindowsNodes|WindowsNativeUnitTestsRunOnEachFilesystem|WindowsGoToolchainRecord|HostControlServerStartsSupervised|LabSizedForUpstreamBackupTiming|LinuxWorkersProvideV2DataEngine|WindowsWorkersOptOutOfV2DataEngine|RobotSuiteDeadlinesAndExclusions|WindowsReplicaDiskIsTheDefaultNTFSDataPath|MultiNodeNetworkIsCalicoBGPLikeProduction|MultiNodeWindowsCalicoIsAdapterWindowsBGP|BaseCheckpointKeyedOnNetwork|WindowsHostServiceProbeCoversTCPUDPAndResolver|RobotScriptSendsSecondSIGINTBeforeKill|RobotScriptKillsRobotThatIgnoresSIGINT|RobotScriptReturnsRobotStatusBeforeDeadline|RetryWithFreshTimeUsesTheTimeOfTheSuccessfulAttempt|ClockSkew|LabNodesRunATimeSource|WindowsAddonUpstreamImagesMatchChart|WindowsWorkersInstallProductionRoles)$$' .
	cd ../e2e/libs && env -u KUBECONFIG $(E2E_PYTHON) -m unittest test_exclude_tests keywords.test_node_scheduling_topology keywords.test_v2_data_engine_nodes keywords.test_snapshot_size_diagnostics keywords.test_topology_keywords workload.test_workload_checksum

media:
	@mkdir -p "$(LABCONTAINERS_MEDIA_DIR)"
	$(PYTHON) package_media.py --repos-root "$(LONGHORN_REPOS_ROOT)" --output-iso "$(LABCONTAINERS_LONGHORN_MEDIA)" $(if $(LABCONTAINERS_MEDIA_EXTRA_DIR),--extra-dir "$(LABCONTAINERS_MEDIA_EXTRA_DIR)")

provision:
	@test -n "$(LABCONTAINERS_CALICO_MEDIA)" || (echo "LABCONTAINERS_CALICO_MEDIA is required" >&2; exit 1)
	@test -n "$(LABCONTAINERS_WINDOWS_RUNTIME_INPUTS)" || (echo "LABCONTAINERS_WINDOWS_RUNTIME_INPUTS is required" >&2; exit 1)
	@test -f "$(LABCONTAINERS_LONGHORN_MEDIA)" || $(MAKE) media
	LABCONTAINERS_PROVISION_MULTINODE=1 \
	LABCONTAINERS_LABD="$(LABCONTAINERS_LABD)" \
	LABCONTAINERS_VM_IMAGE="$(LABCONTAINERS_VM_IMAGE)" \
	LABCONTAINERS_WINDOWS_IMAGE="$(LABCONTAINERS_WINDOWS_IMAGE)" \
	LABCONTAINERS_LONGHORN_MEDIA="$(LABCONTAINERS_LONGHORN_MEDIA)" \
	LABCONTAINERS_STATE_DIR="$(LABCONTAINERS_STATE_DIR)" \
	$(GO) test -v -timeout 90m -run '^TestProvisionMultiNodeMixedCluster$$' .

test-clock:
	LABCONTAINERS_STATE_DIR="$(LABCONTAINERS_STATE_DIR)" \
	$(GO) test -v -timeout 40m -run '^TestMixedClusterClocksSyncedAfterPowerCycle$$' .

test-windows-unit:
	LABCONTAINERS_RUN_WINDOWS_UNIT=1 \
	LABCONTAINERS_STATE_DIR="$(LABCONTAINERS_STATE_DIR)" \
	$(GO) test -v -timeout 75m -run '^TestMixedClusterWindowsNativeUnitTests$$' .

# Pre-fix builds placed under extra\ by package_media.py --extra-dir; each
# must fail. Not part of qualify-all.
test-windows-unit-red:
	LABCONTAINERS_RUN_WINDOWS_UNIT_RED=1 \
	LABCONTAINERS_STATE_DIR="$(LABCONTAINERS_STATE_DIR)" \
	$(GO) test -v -timeout 75m -run '^TestMixedClusterWindowsNativeUnitRedBaseline$$' .

test-robot:
	LABCONTAINERS_RUN_ROBOT=1 \
	LABCONTAINERS_RESTORE_CLEAN=$${LABCONTAINERS_RESTORE_CLEAN:-1} \
	LABCONTAINERS_STATE_DIR="$(LABCONTAINERS_STATE_DIR)" \
	$(GO) test -v -timeout 30h -run '^TestMixedClusterLonghornRobotSuites$$' .

test-pytest:
	LABCONTAINERS_RUN_PYTEST=1 \
	LABCONTAINERS_RESTORE_CLEAN=$${LABCONTAINERS_RESTORE_CLEAN:-1} \
	LABCONTAINERS_STATE_DIR="$(LABCONTAINERS_STATE_DIR)" \
	$(GO) test -v -timeout 8h -run '^TestMixedClusterPytestIntegrationSuite$$' .

test-windows-extended:
	LABCONTAINERS_RUN_WINDOWS_EXTENDED=1 \
	LABCONTAINERS_RESTORE_CLEAN=$${LABCONTAINERS_RESTORE_CLEAN:-1} \
	LABCONTAINERS_STATE_DIR="$(LABCONTAINERS_STATE_DIR)" \
	$(GO) test -v -timeout 90m -run '^TestMixedClusterWindowsV1ExtendedLifecycleAndChaos$$' .

test-strict-local-drain:
	LABCONTAINERS_RUN_STRICT_LOCAL_DRAIN=1 \
	LABCONTAINERS_RESTORE_CLEAN=$${LABCONTAINERS_RESTORE_CLEAN:-1} \
	LABCONTAINERS_STATE_DIR="$(LABCONTAINERS_STATE_DIR)" \
	$(GO) test -v -timeout 40m -run '^TestMixedClusterStrictLocalDrainDetach$$' .

test-upgrade:
	LABCONTAINERS_RUN_UPGRADE_1122=1 \
	LABCONTAINERS_STATE_DIR="$(LABCONTAINERS_STATE_DIR)" \
	$(GO) test -v -timeout 90m -run '^TestMixedClusterLiveUpgrade1122To1130$$' .

clean-session:
	LABCONTAINERS_CLEANUP_MULTINODE=1 \
	LABCONTAINERS_STATE_DIR="$(LABCONTAINERS_STATE_DIR)" \
	$(GO) test -v -timeout 10m -run '^TestCleanupMultiNodeMixedCluster$$' .

qualify-all: test-contracts provision test-windows-unit test-clock test-robot test-pytest test-windows-extended test-strict-local-drain test-upgrade

exec:
	@LABCONTAINERS_EXEC_NODE="$(NODE)" LABCONTAINERS_EXEC_CMD="$(CMD)" \
	LABCONTAINERS_STATE_DIR="$(LABCONTAINERS_STATE_DIR)" \
	$(GO) test -v -count=1 -timeout 10m -run '^TestExecOnKeptNode$$' .
