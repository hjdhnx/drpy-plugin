# Build the Android ARM64 market binary using Android's libc DNS resolver.
param(
    [string]$Ndk = $env:ANDROID_NDK_HOME,
    [string]$Output = 'build/mediaProxy-android'
)

$ErrorActionPreference = 'Stop'
if (-not $Ndk) {
    throw 'Set ANDROID_NDK_HOME or pass -Ndk with the Android NDK path.'
}
$clang = (Resolve-Path (Join-Path $Ndk 'toolchains/llvm/prebuilt/windows-x86_64/bin/clang.exe')).Path.Replace('\', '/')
$names = @('GOOS', 'GOARCH', 'CGO_ENABLED', 'CC')
$saved = @{}
foreach ($name in $names) {
    $saved[$name] = [Environment]::GetEnvironmentVariable($name)
}
Push-Location "$PSScriptRoot/.."
try {
    $env:GOOS = 'android'
    $env:GOARCH = 'arm64'
    $env:CGO_ENABLED = '1'
    $env:CC = '"{0}" --target=aarch64-linux-android24' -f $clang
    go build -mod=readonly -trimpath -ldflags='-s -w' -o $Output .
    if ($LASTEXITCODE -ne 0) {
        throw 'Android market binary build failed.'
    }
} finally {
    Pop-Location
    foreach ($name in $names) {
        [Environment]::SetEnvironmentVariable($name, $saved[$name])
    }
}
