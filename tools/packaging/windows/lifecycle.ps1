# Embedded in Setup and Uninstall. Never execute code from an old installation
# to manage the service. Only the registered helper runs as LocalSystem.
param([ValidateSet('prepare','start','commit','rollbackFresh','rollbackUpgrade','remove')] [string] $Action)
$ErrorActionPreference = 'Stop'
$root = Join-Path ([Environment]::GetFolderPath('ProgramFiles')) 'EverNet'
$backup = "$root.rollback"
$name = 'EverNetMeshHelper'
$image = '"' + $root + '\evernet-tun-helper.exe"'
$trusted = @('S-1-5-32-544', 'S-1-5-18')
$read = [int][Security.AccessControl.FileSystemRights]'ReadAndExecute,Synchronize'

function Assert-Protected($item, [switch] $ServiceData, [switch] $Shallow) {
    if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) {
        throw 'Unexpected link in installation'
    }
    $acl = $item.GetAccessControl()
    if ($acl.GetOwner([Security.Principal.SecurityIdentifier]).Value -notin $trusted) {
        throw 'Unexpected installation owner'
    }
    $readable = $false
    foreach ($rule in $acl.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier])) {
        $sid = $rule.IdentityReference.Value
        $rights = [int]$rule.FileSystemRights
        if ($rule.AccessControlType -ne 'Allow' -or ($sid -notin $trusted -and ($rights -band (-bnot $read)))) {
            throw 'Unsafe or restrictive installation permissions'
        }
        if ($sid -eq 'S-1-5-32-545' -and ($rights -band $read) -eq $read -and
            !($rule.PropagationFlags -band [Security.AccessControl.PropagationFlags]::InheritOnly)) {
            $readable = $true
        }
    }
    if (!$ServiceData -and !$readable) { throw 'Missing Users read and execute permission' }
    if (!$Shallow -and $item -is [IO.DirectoryInfo]) {
        foreach ($child in $item.GetFileSystemInfos()) { Assert-Protected $child -ServiceData:$ServiceData }
    }
}

function Remove-ServiceLogs {
    $data = Join-Path ([Environment]::GetFolderPath('CommonApplicationData')) 'EverNet'
    if (!(Test-Path -LiteralPath $data)) { return }
    $dataDir = Get-Item -Force -LiteralPath $data
    Assert-Protected $dataDir -ServiceData -Shallow
    $logs = Join-Path $data 'logs'
    if (!(Test-Path -LiteralPath $logs)) { return }
    $logDir = Get-Item -Force -LiteralPath $logs
    if (!$logDir.PSIsContainer) { throw 'Unexpected service log path' }
    Assert-Protected $logDir -ServiceData
    $logDir.Delete($true)
}

function New-InstallDirectory {
    # Exclude inherited TrustedInstaller writes from the moment of creation.
    $acl = New-Object Security.AccessControl.DirectorySecurity
    $acl.SetSecurityDescriptorSddlForm('O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)')
    $directory = [IO.Directory]::CreateDirectory($root, $acl)
    Assert-Protected $directory
}

function Get-MeshService {
    $service = Get-CimInstance Win32_Service -Filter "Name='$name'"
    if ($service -and ($service.PathName -ne $image -or $service.StartName -ne 'LocalSystem')) {
        throw 'Unexpected service registration'
    }
    return $service
}

function Stop-Desktop {
    $paths = @("$root\EverNet.exe", "$root\evernet-matrix-helper.exe",
               "$root\easytier\easytier-core.exe", "$root\easytier\easytier-cli.exe")
    foreach ($path in $paths) {
        $base = [IO.Path]::GetFileNameWithoutExtension($path)
        foreach ($process in [Diagnostics.Process]::GetProcessesByName($base)) {
            try {
                # Explicit getters propagate access errors. Hold the handle across
                # image inspection and shutdown to prevent PID reuse.
                $handle = $process.get_Handle()
                $actual = $process.get_MainModule().FileName
                if (!$handle -or !$actual) { throw 'Cannot inspect an application process' }
                if ($actual -ne $path) { continue }
                if ($process.CloseMainWindow() -and $process.WaitForExit(10000)) { continue }
                if (!$process.get_HasExited()) { $process.Kill() }
                if (!$process.WaitForExit(10000)) { throw 'Close EverNet and retry' }
            } catch {
                if (!$process.get_HasExited()) { throw }
            } finally {
                $process.Dispose()
            }
        }
    }
}

function Stop-Helper($service) {
    if ($service.State -ne 'Running') { throw 'Wait for the mesh service and retry' }
    $helper = Get-Process -Id $service.ProcessId
    $null = $helper.get_Handle()
    Stop-Service -Name $name
    if (!$helper.WaitForExit(30000) -or (Get-MeshService).ExitCode -ne 0) {
        throw 'Mesh cleanup failed'
    }
}

function Remove-Helper {
    & "$env:SystemRoot\System32\sc.exe" delete $name
    if ($LASTEXITCODE -ne 0 -or (Get-MeshService)) { throw 'Service removal failed' }
}

function Restore-Installation([bool] $upgrade) {
    $service = Get-MeshService
    # Moving the old tree back commits the file restore. If SCM startup then
    # fails, DeinitializeSetup can retry only that final step.
    if (!$upgrade -or [IO.Directory]::Exists($backup)) {
        if ($service -and $service.State -ne 'Stopped') { Stop-Helper $service }
        if (!$upgrade -and $service) { Remove-Helper }
        if ([IO.Directory]::Exists($root)) { [IO.Directory]::Delete($root, $true) }
        if ($upgrade) { [IO.Directory]::Move($backup, $root) }
    }
    if ($upgrade -and (Get-MeshService).State -ne 'Running') {
        Start-Service -Name $name
    }
}

if ($Action -eq 'rollbackUpgrade') { Restore-Installation $true; return }
if ($Action -eq 'rollbackFresh') { Restore-Installation $false; return }
if ($Action -eq 'commit') {
    if ([IO.Directory]::Exists($backup)) { [IO.Directory]::Delete($backup, $true) }
    return
}

$service = Get-MeshService
if ($Action -eq 'prepare' -and (Test-Path -LiteralPath $backup)) {
    throw 'Resolve previous EverNet rollback directory first'
}
if ($Action -eq 'prepare' -and !$service -and !(Test-Path -LiteralPath $root)) {
    New-InstallDirectory
    return
}
$directory = Get-Item -Force -LiteralPath $root
if (!$directory.PSIsContainer -or !$directory.GetAccessControl().AreAccessRulesProtected) {
    throw 'Unprotected installation directory'
}
Assert-Protected $directory

if ($Action -eq 'start') {
    if (!$service) {
        New-Service -Name $name -BinaryPathName $image -StartupType Automatic | Out-Null
    } else {
        Set-Service -Name $name -StartupType Automatic
    }
    Start-Service -Name $name
    if ((Get-MeshService).State -ne 'Running') { throw 'Mesh service startup failed' }
    # A crash kills the DNS lease process too. Restart the service to reap
    # its journal. Normal SCM stops during rollback must stay stopped.
    & "$env:SystemRoot\System32\sc.exe" failure $name reset= 86400 actions= restart/3000/restart/10000/restart/60000
    if ($LASTEXITCODE -ne 0) { throw 'Mesh service recovery configuration failed' }
    return
}

if ($Action -eq 'prepare' -and (!$service -or !(Test-Path -LiteralPath "$root\unins000.exe"))) {
    throw 'Unrecognized previous installation'
}
Stop-Desktop
if ($service) {
    # Startup and normal SCM stop both run ownership-aware journal cleanup.
    if ($service.State -eq 'Stopped') {
        Start-Service -Name $name
        $service = Get-MeshService
    }
    try {
        Stop-Helper $service
        if ($Action -eq 'remove') {
            Remove-ServiceLogs
            Remove-Helper
            return
        }
        # Preserve the entire previous tree, including its uninstaller and ACLs.
        [IO.Directory]::Move($root, $backup)
    } catch {
        if ((Get-MeshService).State -eq 'Stopped') { Start-Service -Name $name }
        throw
    }
    try { New-InstallDirectory } catch { Restore-Installation $true; throw }
}
elseif ($Action -eq 'remove') {
    Remove-ServiceLogs
}
