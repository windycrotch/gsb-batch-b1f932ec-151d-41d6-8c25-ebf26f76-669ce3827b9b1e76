[CmdletBinding()]
param(
    [string]$Version = $env:GGCTX_VERSION,
    [string]$InstallDir = $(if ($env:GGCTX_INSTALL_DIR) { $env:GGCTX_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA "gographctx\bin" })
)

$ErrorActionPreference = "Stop"

$Repo = "roshankumar0036singh/gographctx"
$BinName = "gographctx.exe"

$Arch = switch ($env:PROCESSOR_ARCHITECTURE) {
    "ARM64" { "arm64" }
    default { "amd64" }
}

if ([string]::IsNullOrWhiteSpace($Version)) {
    $release = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest" -Headers @{ "User-Agent" = "gographctx-installer" }
    $Version = $release.tag_name
    if ([string]::IsNullOrWhiteSpace($Version)) {
        throw "Could not resolve latest release tag for $Repo. Specify -Version (e.g. v0.1.0) or install with: go install github.com/$Repo/cmd/gographctx@latest"
    }
}

$CleanVer = $Version.TrimStart("v")
$Archive = "gographctx_${CleanVer}_windows_${Arch}.zip"
$BaseUrl = "https://github.com/$Repo/releases/download/$Version"

$TempDir = Join-Path ([System.IO.Path]::GetTempPath()) ("ggctx-install-" + [guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $TempDir -Force | Out-Null

try {
    $ArchivePath = Join-Path $TempDir $Archive
    $ChecksumPath = Join-Path $TempDir "checksums.txt"

    Write-Host "Downloading $Archive ($Version)..."
    Invoke-WebRequest -Uri "$BaseUrl/$Archive" -OutFile $ArchivePath
    Invoke-WebRequest -Uri "$BaseUrl/checksums.txt" -OutFile $ChecksumPath

    $ExpectedLine = Get-Content $ChecksumPath | Where-Object { $_ -match "\s$([regex]::Escape($Archive))$" } | Select-Object -First 1
    if (-not $ExpectedLine) {
        throw "Missing checksum entry for $Archive in checksums.txt"
    }
    $ExpectedHash = ($ExpectedLine -split "\s+")[0].ToLowerInvariant()
    $ActualHash = (Get-FileHash -Path $ArchivePath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($ActualHash -ne $ExpectedHash) {
        throw "Checksum mismatch for ${Archive}: expected $ExpectedHash, got $ActualHash"
    }

    Expand-Archive -Path $ArchivePath -DestinationPath $TempDir -Force
    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null

    $TargetExe = Join-Path $InstallDir $BinName
    Copy-Item -Path (Join-Path $TempDir $BinName) -Destination $TargetExe -Force

    $UserPath = [Environment]::GetEnvironmentVariable("Path", "User")
    if ([string]::IsNullOrWhiteSpace($UserPath)) {
        [Environment]::SetEnvironmentVariable("Path", $InstallDir, "User")
        $env:Path = "$env:Path;$InstallDir"
    } elseif (($UserPath -split ";") -notcontains $InstallDir) {
        [Environment]::SetEnvironmentVariable("Path", "$UserPath;$InstallDir", "User")
        $env:Path = "$env:Path;$InstallDir"
    }

    Write-Host "Installed gographctx to $TargetExe"
    & $TargetExe version
} finally {
    Remove-Item -Path $TempDir -Recurse -Force -ErrorAction SilentlyContinue
}
