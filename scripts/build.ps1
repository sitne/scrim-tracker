param(
    [string]$Version = "0.1.0",
    [switch]$Zip
)

$ErrorActionPreference = "Stop"

if ($Version -notmatch '^[0-9A-Za-z][0-9A-Za-z._-]{0,63}$') {
    throw "Invalid Version format: $Version"
}

$Root = Split-Path -Parent $PSScriptRoot
$PrevCGO = $env:CGO_ENABLED
$PrevGOOS = $env:GOOS
$PrevGOARCH = $env:GOARCH

Push-Location $Root
try {
    $DistDir = Join-Path $Root "dist"
    if (Test-Path $DistDir) {
        Remove-Item -Path (Join-Path $DistDir "*") -Force -Recurse
    } else {
        New-Item -ItemType Directory -Force -Path $DistDir | Out-Null
    }

    Write-Host "[1/5] Running go vet..."
    go vet ./...
    if ($LASTEXITCODE -ne 0) { throw "go vet failed" }

    Write-Host "[2/5] Running go test..."
    go test -count=1 ./...
    if ($LASTEXITCODE -ne 0) { throw "go test failed" }

    $GuiOut = Join-Path $DistDir "scrim-tracker.exe"
    $CliOut = Join-Path $DistDir "scrim-tracker-console.exe"

    Write-Host "[3/5] Building Windows tray binary ($GuiOut)..."
    $env:CGO_ENABLED = "0"
    $env:GOOS = "windows"
    $env:GOARCH = "amd64"
    go build -trimpath -ldflags="-H=windowsgui -s -w -X main.Version=$Version" -o $GuiOut ./cmd/scrim-tracker
    if ($LASTEXITCODE -ne 0) { throw "GUI build failed" }

    Write-Host "[4/5] Building console/debug binary ($CliOut)..."
    go build -trimpath -ldflags="-s -w -X main.Version=$Version" -o $CliOut ./cmd/scrim-tracker
    if ($LASTEXITCODE -ne 0) { throw "Console build failed" }

    $Targets = @($GuiOut, $CliOut)

    if ($Zip) {
        $ZipPath = Join-Path $DistDir "scrim-tracker-v$Version-windows-amd64.zip"
        if (Test-Path $ZipPath) { Remove-Item $ZipPath -Force }
        Compress-Archive -Path $GuiOut -DestinationPath $ZipPath
        $Targets += $ZipPath
        Write-Host "Created distribution zip: $ZipPath"
    }

    Write-Host "[5/5] Generating SHA256SUMS.txt..."
    $SumsPath = Join-Path $DistDir "SHA256SUMS.txt"
    $Lines = [string[]]@(foreach ($f in $Targets) {
        $h = (Get-FileHash -Algorithm SHA256 -Path $f).Hash.ToLowerInvariant()
        "$h  $(Split-Path -Leaf $f)"
    })
    $Utf8NoBom = New-Object System.Text.UTF8Encoding $false
    [System.IO.File]::WriteAllLines($SumsPath, $Lines, $Utf8NoBom)

    Get-Item $Targets | Select-Object Name, @{N="SizeMB";E={[math]::Round($_.Length / 1MB, 2)}}, LastWriteTime | Format-Table -AutoSize
    Write-Host "SHA256SUMS:"
    Get-Content $SumsPath
} finally {
    $env:CGO_ENABLED = $PrevCGO
    $env:GOOS = $PrevGOOS
    $env:GOARCH = $PrevGOARCH
    Pop-Location
}
