# Run after build-core.ps1. Reuse the freshly built objects except the three
# translation units included by the test for access to the worker and startup.
$ErrorActionPreference = 'Stop'
$root = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..'))
$src = Join-Path $root '.cache\core-src'
$wd = Join-Path $root '.cache\windivert\WinDivert-2.2.2-A'
$out = Join-Path $root '.cache\test-udp-relay'
$test = Join-Path $PSScriptRoot 'testdata\udp_relay.c'
$vswhere = Join-Path ${env:ProgramFiles(x86)} 'Microsoft Visual Studio\Installer\vswhere.exe'
$vs = & $vswhere -latest -products * -requires Microsoft.VisualStudio.Component.VC.Tools.x86.x64 -property installationPath
$vcvars = Join-Path $vs 'VC\Auxiliary\Build\vcvarsall.bat'
$objects = (Get-ChildItem -LiteralPath $src -Filter '*.obj' |
    Where-Object { $_.Name -notin 'ProxyBridge.obj', 'pb_udp.obj', 'pb_relay.obj' } |
    ForEach-Object { '"' + $_.FullName + '"' }) -join ' '
if (!$objects) { throw 'Run scripts/build-core.ps1 first' }
New-Item -ItemType Directory -Force -Path $out | Out-Null
Copy-Item -LiteralPath "$wd\x64\WinDivert.dll" -Destination $out -Force
Push-Location -LiteralPath $out
try {
    $flags = '/nologo /utf-8 /O2 /D_CRT_SECURE_NO_WARNINGS /D_WINSOCK_DEPRECATED_NO_WARNINGS /DPROXYBRIDGE_EXPORTS'
    $cmd = "`"$vcvars`" x64 >nul && cl.exe $flags /I`"$src`" /I`"$wd\include`" `"$test`" $objects " +
        "/link /LTCG /LIBPATH:`"$wd\x64`" WinDivert.lib ws2_32.lib iphlpapi.lib"
    cmd.exe /c $cmd
    if ($LASTEXITCODE) { throw 'UDP relay test build failed' }
    & .\udp_relay.exe
    if ($LASTEXITCODE) { throw 'UDP relay test failed' }
} finally {
    Pop-Location
}
