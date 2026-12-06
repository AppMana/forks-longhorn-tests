*** Settings ***
Documentation    Windows Server V1 engine, replica, CSI, ReFS, mixed-replica, and live-upgrade coverage

Test Tags    regression    windows    v1

Resource    ../../keywords/variables.resource
Resource    ../../keywords/common.resource
Resource    ../../keywords/storageclass.resource
Resource    ../../keywords/persistentvolumeclaim.resource
Resource    ../../keywords/deployment.resource
Resource    ../../keywords/workload.resource
Resource    ../../keywords/engine_image.resource
Resource    ../../keywords/setting.resource
Resource    ../../keywords/replica.resource
Resource    ../../keywords/node.resource
Resource    ../../keywords/volume.resource
Resource    ../../keywords/snapshot.resource

Test Setup       Set Up Windows Test Environment
Test Teardown    Cleanup test resources

*** Test Cases ***
Test Windows HostProcess Sandbox Mount Compatibility
    [Tags]    coretest    containerd    hostprocess
    Require Windows Engine Topology
    ${windows_node}=    Find Topology Node    windows    ntfs
    Assert Windows Containerd Sandbox Mounts    ${windows_node}

Test Windows NTFS RWO Volume
    [Tags]    coretest    rwo    ntfs
    Require Windows Engine Topology
    ${windows_node}=    Find Topology Node    windows    ntfs
    ${selector}=    Set Variable    {"kubernetes.io/hostname":"${windows_node}"}
    Given Create storageclass windows-ntfs with    numberOfReplicas=2    dataEngine=v1    fsType=ntfs
    And Create persistentvolumeclaim windows-ntfs    volume_type=RWO    sc_name=windows-ntfs
    When Create deployment windows-ntfs with persistentvolumeclaim windows-ntfs    operating_system=windows    node_selector=${selector}
    And Write 16 MB data to file data.bin in deployment windows-ntfs
    Then Check deployment windows-ntfs data in file data.bin is intact
    And Check deployment windows-ntfs pod is running on node ${windows_node}

Test Windows Strict Local NTFS Volume
    [Tags]    coretest    rwo    ntfs    strict-local
    Require Windows Engine Topology
    ${windows_node}=    Find Topology Node    windows    ntfs
    ${selector}=    Set Variable    {"kubernetes.io/hostname":"${windows_node}"}
    Given Create storageclass windows-strict-local with    numberOfReplicas=1    dataEngine=v1    dataLocality=strict-local    fsType=ntfs
    And Create persistentvolumeclaim windows-strict-local    volume_type=RWO    sc_name=windows-strict-local
    When Create deployment windows-strict-local with persistentvolumeclaim windows-strict-local    operating_system=windows    node_selector=${selector}
    Then Volume of deployment windows-strict-local replicas should be on nodes    ${windows_node}
    And Write 16 MB data to file data.bin in deployment windows-strict-local
    And Check deployment windows-strict-local data in file data.bin is intact

Test Windows ReFS RWO Volume
    [Tags]    coretest    rwo    refs
    Require Windows Engine Topology
    ${refs_node}=    Find Topology Node    windows    refs
    ${selector}=    Set Variable    {"kubernetes.io/hostname":"${refs_node}"}
    Given Create storageclass windows-refs with    numberOfReplicas=2    dataEngine=v1    fsType=refs
    And Create persistentvolumeclaim windows-refs    volume_type=RWO    sc_name=windows-refs
    When Create deployment windows-refs with persistentvolumeclaim windows-refs    operating_system=windows    node_selector=${selector}
    And Write 16 MB data to file data.bin in deployment windows-refs
    Then Check deployment windows-refs data in file data.bin is intact
    And Check deployment windows-refs pod is running on node ${refs_node}

Test Windows Engine Live Upgrade Preserves Continuous IO
    [Tags]    coretest    rwo    ntfs    engine-upgrade    upgrade    continuous-io
    Require Windows Engine Topology
    ${windows_node}=    Find Topology Node    windows    ntfs
    ${selector}=    Set Variable    {"kubernetes.io/hostname":"${windows_node}"}
    ${target_engine_image}=    Get default engine image name
    Given Create compatible Windows engine image
    And Create storageclass windows-upgrade with    numberOfReplicas=2    dataEngine=v1    fsType=ntfs
    And Create persistentvolumeclaim windows-upgrade    volume_type=RWO    sc_name=windows-upgrade
    ${claim_name}=    Generate Name With Suffix    claim    windows-upgrade
    ${volume_name}=    Get Volume Name From Persistentvolumeclaim    ${claim_name}
    And Upgrade Engine Image    ${volume_name}    ${compatible_engine_image_name}
    And Wait For Engine Image Upgrade Completed    ${volume_name}    ${compatible_engine_image_name}
    And Create deployment windows-upgrade with persistentvolumeclaim windows-upgrade    operating_system=windows    node_selector=${selector}
    And Get deployment windows-upgrade pod name
    And Write 16 MB data to file checkpoint.bin in deployment windows-upgrade
    ${deployment_name}=    Generate Name With Suffix    deployment    windows-upgrade
    And Wait For Engine Image Upgrade Completed    ${volume_name}    ${compatible_engine_image_name}
    And Keep writing data to pod of deployment windows-upgrade    4
    ${iscsi_state}=    Capture Windows Iscsi State For Workload    ${deployment_name}
    And Start Windows Engine Overlap Probe For Workload    ${deployment_name}
    TRY
        When Upgrade Engine Image    ${volume_name}    ${target_engine_image}
        And Wait For Engine Image Upgrade Completed    ${volume_name}    ${target_engine_image}
        Then Assert Windows Engine Overlap Probe Succeeded
        And Assert Windows Iscsi State For Workload Is Unchanged    ${deployment_name}    ${iscsi_state}
        Then Check deployment windows-upgrade data in file checkpoint.bin is intact
        And Check deployment windows-upgrade pod not restarted
    FINALLY
        Stop writing data to pod of deployment windows-upgrade
    END

Test Windows Engine With Windows And Linux Replicas
    [Tags]    coretest    rwo    ntfs    mixed-replicas
    Require Mixed Replica Topology
    ${windows_node}=    Find Topology Node    windows    ntfs
    ${linux_node}=    Find Topology Node    linux    ext4
    ${selector}=    Set Variable    {"kubernetes.io/hostname":"${windows_node}"}
    Given Set Node Tags    ${windows_node}    windows-mixed-test
    And Set Node Tags    ${linux_node}    windows-mixed-test
    And Create storageclass windows-mixed with    numberOfReplicas=2    dataEngine=v1    fsType=ntfs    nodeSelector=windows-mixed-test
    And Create persistentvolumeclaim windows-mixed    volume_type=RWO    sc_name=windows-mixed
    When Create deployment windows-mixed with persistentvolumeclaim windows-mixed    operating_system=windows    node_selector=${selector}
    Then Volume of deployment windows-mixed replicas should be on nodes    ${windows_node}    ${linux_node}
    And Write 16 MB data to file data.bin in deployment windows-mixed
    And Check deployment windows-mixed data in file data.bin is intact

Test Linux Engine With Linux And Windows Replicas
    [Tags]    coretest    rwo    mixed-replicas
    Require Linux Mixed Replica Topology
    ${linux_node}=    Find Topology Node    linux    ext4
    ${windows_node}=    Find Topology Node    windows    ntfs
    ${selector}=    Set Variable    {"kubernetes.io/hostname":"${linux_node}"}
    Given Set Node Tags    ${linux_node}    linux-windows-mixed-test
    And Set Node Tags    ${windows_node}    linux-windows-mixed-test
    And Create storageclass linux-windows-mixed with    numberOfReplicas=2    dataEngine=v1    fsType=ext4    nodeSelector=linux-windows-mixed-test
    And Create persistentvolumeclaim linux-windows-mixed    volume_type=RWO    sc_name=linux-windows-mixed
    When Create deployment linux-windows-mixed with persistentvolumeclaim linux-windows-mixed    operating_system=linux    node_selector=${selector}
    Then Volume of deployment linux-windows-mixed replicas should be on nodes    ${linux_node}    ${windows_node}
    And Write 16 MB data to file data.bin in deployment linux-windows-mixed
    And Check deployment linux-windows-mixed data in file data.bin is intact

Test Linux And Windows Replicas Hold The Same Snapshots After Partial Allocation Unit Writes
    [Tags]    coretest    mixed-replicas    snapshot
    [Documentation]
    ...    NTFS allocates sparse files in 64 KiB units. 4 KiB writes, random
    ...    and zero, inside units that hold a snapshot's data must leave a Windows
    ...    replica with the same snapshot bytes as a Linux replica, so the snapshot
    ...    checksum vote agrees, and the Windows replica must read the volume
    ...    exactly after it reopens and when it alone serves reads. Rebuilds in
    ...    both directions must keep both properties.
    Require Linux Mixed Replica Topology
    ${linux_node}=    Find Topology Node    linux    ext4
    ${windows_node}=    Find Topology Node    windows    ntfs
    Given Setting snapshot-data-integrity is set to {"v1":"enabled","v2":"disabled"}
    And Setting snapshot-data-integrity-immediate-check-after-snapshot-creation is set to {"v1":"true","v2":"false"}
    And Set Node Tags    ${linux_node}    checksum-mixed-test
    And Set Node Tags    ${windows_node}    checksum-mixed-test
    @{node_selector}=    Create List    checksum-mixed-test
    And Create volume 0 with    size=64Mi    numberOfReplicas=2    dataEngine=v1    nodeSelector=${node_selector}
    ${volume_name}=    generate_name_with_suffix    volume    0
    And attach_volume    ${volume_name}    ${linux_node}
    And Wait for volume 0 healthy
    And Write 16 Mi data to volume 0
    And Create snapshot 0 of volume 0
    And Wait for volume 0 snapshot 0 checksum to be calculated

    FOR    ${block}    IN    3    37    1029    2047
        write_volume_block    ${volume_name}    ${block}
    END
    FOR    ${block}    IN    70    1500
        write_volume_block    ${volume_name}    ${block}    zero=true
    END
    When Create snapshot 1 of volume 0
    Then Wait for volume 0 snapshot 1 checksum to be calculated
    ${expected}=    get_volume_checksum_direct    ${volume_name}    16

    When Detach volume 0
    And Wait for volume 0 detached
    And attach_volume    ${volume_name}    ${linux_node}
    And Wait for volume 0 healthy
    And delete_volume_replica_on_node_name    ${volume_name}    ${linux_node}
    ${windows_only}=    get_volume_checksum_direct    ${volume_name}    16
    Then Should Be Equal    ${windows_only}    ${expected}

    When Wait for volume 0 healthy
    And Create snapshot 2 of volume 0
    Then Wait for volume 0 snapshot 2 checksum to be calculated
    When delete_volume_replica_on_node_name    ${volume_name}    ${windows_node}
    ${linux_rebuilt_from_windows}=    get_volume_checksum_direct    ${volume_name}    16
    Then Should Be Equal    ${linux_rebuilt_from_windows}    ${expected}

    When Wait for volume 0 healthy
    And Create snapshot 3 of volume 0
    Then Wait for volume 0 snapshot 3 checksum to be calculated
    When delete_volume_replica_on_node_name    ${volume_name}    ${linux_node}
    ${windows_rebuilt_from_linux}=    get_volume_checksum_direct    ${volume_name}    16
    Then Should Be Equal    ${windows_rebuilt_from_linux}    ${expected}
    And Wait for volume 0 healthy

Test Windows Online Expansion Is Tracked As A Known Gap
    [Tags]    expansion
    Require Windows Engine Topology
    ${windows_node}=    Find Topology Node    windows    ntfs
    ${selector}=    Set Variable    {"kubernetes.io/hostname":"${windows_node}"}
    Given Create storageclass windows-expand with    numberOfReplicas=2    dataEngine=v1    fsType=ntfs
    And Create persistentvolumeclaim windows-expand    volume_type=RWO    sc_name=windows-expand
    And Create deployment windows-expand with persistentvolumeclaim windows-expand    operating_system=windows    node_selector=${selector}
    When Expand persistentvolumeclaim windows-expand size to 3Gi
    Then Wait for deployment windows-expand volume size expanded

*** Keywords ***
Set Up Windows Test Environment
    ${topology}=    Get Environment Variable    LONGHORN_TEST_TOPOLOGY    linux
    IF    not $topology.startswith('windows') and $topology not in ('linux-mixed-replicas', 'full')
        Skip    Windows V1 tests require a Windows VM topology
    END
    Set up test environment

Require Mixed Replica Topology
    ${topology}=    Get Environment Variable    LONGHORN_TEST_TOPOLOGY    linux
    IF    'mixed-replicas' not in $topology and $topology not in ('windows-gate', 'full')
        Skip    This test requires the windows-mixed-replicas topology
    END

Require Windows Engine Topology
    ${topology}=    Get Environment Variable    LONGHORN_TEST_TOPOLOGY    linux
    IF    not $topology.startswith('windows') and $topology != 'full'
        Skip    This test requires a Windows engine topology
    END

Require Linux Mixed Replica Topology
    ${topology}=    Get Environment Variable    LONGHORN_TEST_TOPOLOGY    linux
    IF    $topology not in ('linux-mixed-replicas', 'windows-gate', 'full')
        Skip    This test requires the linux-mixed-replicas topology
    END
