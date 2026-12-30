param([Parameter(Mandatory)][string]$Path)

$ErrorActionPreference = 'Stop'
$signature = Get-AuthenticodeSignature -LiteralPath $Path
$version = (Get-Item -LiteralPath $Path).VersionInfo
if ($signature.Status -ne 'Valid' -or
    $signature.SignerCertificate.Subject -notmatch '(^|,\s*)O=Microsoft Corporation(,|$)' -or
    $version.CompanyName -ne 'Microsoft Corporation' -or
    $version.OriginalFilename -ne 'vcruntime140.dll') {
    throw 'Expected a valid Microsoft-signed vcruntime140.dll'
}
