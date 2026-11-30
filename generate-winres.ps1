# generate-winres.ps1 - Generate the Windows VERSIONINFO/manifest resource object.
#
# Produces resource_windows_amd64.syso, which the Go linker embeds automatically
# into windows/amd64 builds only (the filename suffix acts as a build constraint).
# Other GOOS/GOARCH targets ignore the file.
#
# Requires: go install github.com/josephspurrier/goversioninfo/cmd/goversioninfo@latest

param(
    [Parameter(Mandatory = $true)][string]$Version,
    [Parameter(Mandatory = $true)][int]$BuildNumber
)

$gvi = Join-Path (& go env GOPATH) "bin\goversioninfo.exe"

if (!(Test-Path $gvi)) {
    Write-Host "WARNING: goversioninfo not found - building WITHOUT version metadata." -ForegroundColor Yellow
    Write-Host "  Install: go install github.com/josephspurrier/goversioninfo/cmd/goversioninfo@latest" -ForegroundColor Yellow
    return
}

# VERSIONINFO stores each component in a 16-bit field.
$parts = @($Version -split '\.') + @('0', '0', '0')
$major = [int]$parts[0]
$minor = [int]$parts[1]
$patch = [int]$parts[2]
$build = $BuildNumber % 65536

$fullVersion = "$major.$minor.$patch.$build"
$syso = Join-Path $PSScriptRoot "resource_windows_amd64.syso"

Push-Location $PSScriptRoot
try {
    # The .syso is linked into windows/amd64 only, so force an amd64 COFF object. goversioninfo
    # otherwise follows the host (v1.7+) or defaults to 386 (older), and the Go linker rejects a
    # 386 object in an amd64 build ("unknown relocation type 7").
    & $gvi `
        -64 -arm=false `
        -o $syso `
        -manifest (Join-Path $PSScriptRoot "logcollector.exe.manifest") `
        -ver-major $major -ver-minor $minor -ver-patch $patch -ver-build $build `
        -product-ver-major $major -product-ver-minor $minor -product-ver-patch $patch -product-ver-build $build `
        -file-version $fullVersion `
        -product-version $fullVersion `
        (Join-Path $PSScriptRoot "versioninfo.json")

    if ($LASTEXITCODE -eq 0) {
        Write-Host "Embedded version resource $fullVersion" -ForegroundColor DarkGray
    } else {
        Write-Host "WARNING: goversioninfo failed - building WITHOUT version metadata." -ForegroundColor Yellow
    }
} finally {
    Pop-Location
}
