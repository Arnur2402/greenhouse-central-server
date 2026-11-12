# Demo on Windows: central server + simulated greenhouses, one command.
#   powershell -ExecutionPolicy Bypass -File scripts\demo.ps1
# Demo page: http://localhost:8080/demo/   (login: admin, password: see -AdminPassword)
# Stop: Ctrl+C
param(
    [string]$AdminPassword = "admin12345",
    [int]$Count = 8
)
$ErrorActionPreference = "Stop"
Set-Location (Split-Path $PSScriptRoot -Parent)

$go = (Get-Command go -ErrorAction SilentlyContinue).Source
if (-not $go) { $go = "C:\Program Files\Go\bin\go.exe" }
if (-not (Test-Path $go)) { throw "Go not found. Install Go 1.22+ (https://go.dev/dl/)." }

$env:CGO_ENABLED = "0"
& $go build -o bin/ ./cmd/...
if ($LASTEXITCODE -ne 0) { throw "build failed" }

$env:ADMIN_PASSWORD = $AdminPassword
$env:SIM_ADMIN_PASSWORD = $AdminPassword
$env:SIM_COUNT = "$Count"

$sim = Start-Process -FilePath "bin\simulator.exe" -ArgumentList "-provision" -NoNewWindow -PassThru
try {
    & "bin\server.exe"
}
finally {
    if (-not $sim.HasExited) { Stop-Process -Id $sim.Id -Force }
}
