[Setup]
AppId=EverNet
AppName=EverNet
AppVersion={#Version}
DefaultDirName={commonpf64}\EverNet
UsePreviousAppDir=no
DisableDirPage=yes
PrivilegesRequired=admin
ArchitecturesAllowed=x64os
ArchitecturesInstallIn64BitMode=x64os
SetupMutex=Global\EverNetSetup
CloseApplications=no
RestartApplications=no
UninstallDisplayIcon={app}\EverNet.exe
OutputBaseFilename=EverNet-{#Version}-windows-amd64
Compression=zip/5

[Files]
Source: "{#Stage}\app\evernet-tun-helper.exe"; Flags: dontcopy
Source: "{#Stage}\app\*"; DestDir: "{app}"; Excludes: "evernet-tun-helper.exe"; Flags: ignoreversion recursesubdirs
Source: "{#Stage}\crt\vcruntime140.dll"; DestDir: "{app}\easytier"; Flags: ignoreversion skipifsourcedoesntexist
Source: "uninstall.ps1"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{commonprograms}\EverNet"; Filename: "{app}\EverNet.exe"; WorkingDir: "{app}"
Name: "{commondesktop}\EverNet"; Filename: "{app}\EverNet.exe"; WorkingDir: "{app}"
Name: "{commonprograms}\Uninstall EverNet"; Filename: "{sys}\WindowsPowerShell\v1.0\powershell.exe"; Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\uninstall.ps1"" ""{uninstallexe}"""; WorkingDir: "{sys}"

[Code]
const
  WebViewKey = 'SOFTWARE\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}';
  Lifecycle =
#include Stage + "\lifecycle.inc"

var
  Prepared: Boolean;
  RollbackAction: String;

function Manage(Action: String): Boolean;
var
  Code: Integer;
  Args: String;
begin
  Args := '-NoProfile -NonInteractive -Command "& ([scriptblock]::Create(' +
    '[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String(''' +
    Lifecycle + ''')))) ' + Action + '"';
  Result := Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
    Args, ExpandConstant('{sys}'), SW_HIDE, ewWaitUntilTerminated, Code) and (Code = 0);
  Log(Format('EverNet %s exit %d', [Action, Code]));
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  VersionString, Helper: String;
begin
  Result := '';
  if CompareText(ExpandConstant('{app}'), ExpandConstant('{commonpf64}\EverNet')) <> 0 then
    Result := 'EverNet requires the default Program Files directory.'
  else if not RegQueryStringValue(HKLM32, WebViewKey, 'pv', VersionString) or
          (VersionString = '') or (VersionString = '0.0.0.0') then
    Result := 'Install Microsoft Edge WebView2 Evergreen Runtime for all users and retry.'
  else if not Prepared then begin
    ExtractTemporaryFile('evernet-tun-helper.exe');
    { Remember which transition to undo even after the previous files move back. }
    if DirExists(ExpandConstant('{app}')) then
      RollbackAction := 'rollbackUpgrade'
    else
      RollbackAction := 'rollbackFresh';
    Prepared := Manage('prepare');
    if not Prepared then begin
      Result := 'Check EverNet permissions, close EverNet and retry mesh service cleanup.';
      exit;
    end;
    { Complete the fallible service transition before Inno commits files or
      uninstall metadata. Exceptions from AfterInstall can be ignored by Setup. }
    Helper := ExpandConstant('{app}\evernet-tun-helper.exe');
    if not FileCopy(ExpandConstant('{tmp}\evernet-tun-helper.exe'), Helper, True) or
       (CompareText(GetSHA256OfFile(Helper), '{#GetSHA256OfFile(Stage + "\app\evernet-tun-helper.exe")}') <> 0) or
       not Manage('start') then begin
      Result := 'EverNetMeshHelper startup failed. Check service and installation permissions.';
      if Manage(RollbackAction) then
        Prepared := False
      else
        Abort;
    end;
  end;
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if CurStep = ssPostInstall then begin
    Prepared := False;
    if not Manage('commit') then
      SuppressibleMsgBox('Check the previous EverNet rollback directory.', mbError, MB_OK, IDOK);
  end;
end;

procedure DeinitializeSetup;
begin
  if Prepared then
    if not Manage(RollbackAction) then
      SuppressibleMsgBox('EverNet rollback failed. Check the previous installation and service.', mbError, MB_OK, IDOK);
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if CurUninstallStep = usUninstall then
    if not Manage('remove') then begin
      SuppressibleMsgBox('EverNet mesh cleanup failed. Close EverNet and retry.', mbError, MB_OK, IDOK);
      Abort;
    end;
end;

[UninstallDelete]
Type: files; Name: "{app}\evernet-tun-helper.exe"
Type: dirifempty; Name: "{app}"
