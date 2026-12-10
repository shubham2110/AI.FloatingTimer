param([switch]$BuildSmokeApp)

$ErrorActionPreference = 'Stop'
$runnerDir = Join-Path $PSScriptRoot 'build/test-runner'
New-Item -ItemType Directory -Path $runnerDir -Force | Out-Null

Push-Location $PSScriptRoot
try {
    if ($BuildSmokeApp) {
        $binary = Join-Path $runnerDir 'OverlayTimer.exe'
        if (Test-Path -LiteralPath $binary) { Remove-Item -LiteralPath $binary }
        go build '-gcflags=all=-N -l' '-ldflags=-s -w -H windowsgui' -o $binary .
        if ($LASTEXITCODE -ne 0) { throw 'Smoke-test build failed.' }
        Write-Output $binary
        return
    }

    $module = go list -m
    if ($LASTEXITCODE -ne 0) { throw 'Could not identify the Go module.' }
    $packages = go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}|{{.Dir}}{{end}}' ./...
    if ($LASTEXITCODE -ne 0) { throw 'Could not list Go test packages.' }
    foreach ($entry in $packages) {
        if (-not $entry) { continue }
        $package, $directory = $entry -split '\|', 2
        $name = $package.Substring($module.Length).TrimStart('/').Replace('/', '-')
        if (-not $name) { $name = 'overlay-timer' }
        $binary = Join-Path $runnerDir "$name.test.exe"
        if (Test-Path -LiteralPath $binary) { Remove-Item -LiteralPath $binary }
        go test -c '-gcflags=all=-N -l' '-ldflags=-s -w' -o $binary $package
        if ($LASTEXITCODE -ne 0) { throw "Could not build tests for $package." }

        Push-Location $directory
        try {
            & $binary '-test.timeout=60s'
            if ($LASTEXITCODE -ne 0) { throw "Tests failed for $package." }
        } finally {
            Pop-Location
        }
    }
} finally {
    Pop-Location
}
