# deko installer for Windows
# Usage: irm https://raw.githubusercontent.com/victoremeka/deko/main/install.ps1 | iex
$ErrorActionPreference = "Stop"

$Repo = "victoremeka/deko"
$InstallDir = if ($env:DEKO_INSTALL_DIR) { $env:DEKO_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA "deko\bin" }
$Version = $env:DEKO_VERSION
$SkipDeps = ($env:DEKO_NO_DEPS -eq "1")

function Write-Step($Num, $Text) {
    Write-Host ""
    Write-Host "[$Num] " -ForegroundColor Cyan -NoNewline
    Write-Host $Text -ForegroundColor White
}
function Write-Ok($Text)   { Write-Host "  + " -ForegroundColor Green -NoNewline; Write-Host $Text }
function Write-Info($Text) { Write-Host "  - " -ForegroundColor DarkGray -NoNewline; Write-Host $Text }
function Write-Warn($Text) { Write-Host "  ! " -ForegroundColor Yellow -NoNewline; Write-Host $Text }

Write-Host ""
Write-Host "  deko" -ForegroundColor Cyan -NoNewline
Write-Host "  stream your screen to any browser" -ForegroundColor DarkGray

# 1. Detect architecture
Write-Step "1/4" "Detecting system"
$Arch = switch ([System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture) {
    "Arm64" { "arm64" }
    default { "amd64" }
}
Write-Ok "Detected windows/$Arch"

# 2. Check runtime dependencies
Write-Step "2/4" "Checking runtime dependencies"
if (-not $SkipDeps) {
    $hasGst = $null -ne (Get-Command gst-inspect-1.0 -ErrorAction SilentlyContinue)
    $hasPy = ($null -ne (Get-Command python3 -ErrorAction SilentlyContinue)) -or ($null -ne (Get-Command python -ErrorAction SilentlyContinue))
    if ($hasGst -and $hasPy) {
        Write-Ok "GStreamer and Python found"
    } else {
        if (-not $hasGst) {
            if (Get-Command winget -ErrorAction SilentlyContinue) {
                Write-Info "Installing GStreamer via winget..."
                winget install --id GStreamer.GStreamer.Complete --silent --accept-package-agreements --accept-source-agreements | Out-Null
            } else {
                Write-Warn "Install GStreamer MSVC runtime (Complete): https://gstreamer.freedesktop.org/download/"
            }
        }
        if (-not $hasPy) {
            if (Get-Command winget -ErrorAction SilentlyContinue) {
                Write-Info "Installing Python 3 via winget..."
                winget install --id Python.Python.3.12 --silent --accept-package-agreements --accept-source-agreements | Out-Null
            } else {
                Write-Warn "Install Python 3 with PyGObject: https://www.python.org/downloads/"
            }
        }
    }
}

# 3. Download & verify release
Write-Step "3/4" "Downloading deko"
if (-not $Version) {
    $release = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest"
    $Version = $release.tag_name
}

$Archive = "deko_${Version}_windows_${Arch}.zip"
$BaseUrl = "https://github.com/$Repo/releases/download/$Version"
$TmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("deko-install-" + [Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $TmpDir | Out-Null

try {
    $ArchivePath = Join-Path $TmpDir $Archive
    $ChecksumsPath = Join-Path $TmpDir "checksums.txt"

    Write-Info "Downloading $Archive..."
    Invoke-WebRequest -Uri "$BaseUrl/$Archive" -OutFile $ArchivePath
    Invoke-WebRequest -Uri "$BaseUrl/checksums.txt" -OutFile $ChecksumsPath

    $Expected = (Get-Content $ChecksumsPath | Where-Object { $_ -match "\s+\*?$([regex]::Escape($Archive))$" } | Select-Object -First 1) -replace "\s+.*$", ""
    if (-not $Expected) { throw "Checksum entry not found for $Archive" }
    $Actual = (Get-FileHash -Path $ArchivePath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($Actual -ne $Expected.ToLowerInvariant()) {
        throw "Checksum mismatch for $Archive (expected $Expected, got $Actual)"
    }
    Write-Ok "Checksum verified ($Version)"

    New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
    Expand-Archive -Path $ArchivePath -DestinationPath $TmpDir -Force
    Copy-Item -Path (Join-Path $TmpDir "deko.exe") -Destination (Join-Path $InstallDir "deko.exe") -Force
    Write-Ok "Installed to $InstallDir\deko.exe"
} finally {
    Remove-Item -Recurse -Force -Path $TmpDir -ErrorAction SilentlyContinue
}

# 4. Add to user PATH & verify
Write-Step "4/4" "Finishing up"
$UserPath = [Environment]::GetEnvironmentVariable("Path", "User")
if (-not ($UserPath -split ";" | Where-Object { $_ -eq $InstallDir })) {
    $NewPath = if ($UserPath) { "$UserPath;$InstallDir" } else { $InstallDir }
    [Environment]::SetEnvironmentVariable("Path", $NewPath, "User")
    $env:Path = "$env:Path;$InstallDir"
    Write-Ok "Added $InstallDir to your user PATH"
}

$InstalledVer = & (Join-Path $InstallDir "deko.exe") -version
Write-Ok "Verified $InstalledVer"

Write-Host ""
Write-Host "  All set!" -ForegroundColor Green
Write-Host "  Open a new terminal and run " -NoNewline
Write-Host "deko" -ForegroundColor White -NoNewline
Write-Host " (or " -NoNewline
Write-Host "deko -test" -ForegroundColor White -NoNewline
Write-Host " for a quick demo)."
Write-Host ""
