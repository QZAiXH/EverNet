# Start Menu entry runs as the interactive user. Only Inno elevates.
# Uninstall via Windows Settings always preserves per-user data.
param([string] $Uninstaller)
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Windows.Forms
$data = Join-Path ([Environment]::GetFolderPath('LocalApplicationData')) 'EverNet'
$choice = 'No'
if (Test-Path -LiteralPath $data) {
    $choice = [Windows.Forms.MessageBox]::Show(
        "Also delete this user's local EverNet data and keys after uninstall? This cannot be undone.$([Environment]::NewLine)$data",
        'Uninstall EverNet', 'YesNoCancel', 'Warning', 'Button2')
}
if ($choice -eq 'Cancel') { return }
$setup = Start-Process -FilePath $Uninstaller -Verb RunAs -Wait -PassThru
if ($choice -eq 'Yes' -and $setup.ExitCode -eq 0 -and !(Test-Path -LiteralPath $Uninstaller)) {
    [IO.Directory]::Delete($data, $true)
}
