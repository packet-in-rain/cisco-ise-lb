$ErrorActionPreference = 'Stop'

# Ensure portable Go is on PATH if installed under %LOCALAPPDATA%\Programs\Go
$portableGo = Join-Path $env:LOCALAPPDATA 'Programs\Go\bin'
if (Test-Path (Join-Path $portableGo 'go.exe')) {
    $env:PATH = "$portableGo;$env:PATH"
}

$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot
try {
    New-Item -ItemType Directory -Force -Path 'dist' | Out-Null

    Write-Host "[1/4] Running Go unit & integration tests..." -ForegroundColor Cyan
    go test -v ./...

    Write-Host "[2/4] Cross-compiling static Linux amd64 binary (dist/iselb-linux-amd64)..." -ForegroundColor Cyan
    $env:CGO_ENABLED = '0'
    $env:GOOS = 'linux'
    $env:GOARCH = 'amd64'
    go build -trimpath -ldflags="-s -w" -o dist/iselb-linux-amd64 ./cmd/iselb

    Write-Host "[3/4] Compiling Windows lab binary (dist/iselb.exe)..." -ForegroundColor Cyan
    $env:GOOS = 'windows'
    $env:GOARCH = 'amd64'
    go build -trimpath -ldflags="-s -w" -o dist/iselb.exe ./cmd/iselb

    Write-Host "[4/4] Packaging Ubuntu 24.04 release bundle (dist/iselb-ubuntu-bundle.tar.gz)..." -ForegroundColor Cyan
    go run ./cmd/packbundle --bin dist/iselb-linux-amd64 --out dist/iselb-ubuntu-bundle.tar.gz

    Write-Host "Build completed successfully!" -ForegroundColor Green
    Get-ChildItem dist | Format-Table Name, Length, LastWriteTime
}
finally {
    Pop-Location
}
