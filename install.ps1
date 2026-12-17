$ErrorActionPreference = "Stop"
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

$Repo = if ($env:AGENT_LEND_REPO) { $env:AGENT_LEND_REPO } else { "Mahmoud-Alshinawy/agent-lend" }
$InstallDir = if ($env:AGENT_LEND_INSTALL_DIR) { $env:AGENT_LEND_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA "agent-lend\bin" }
$Version = $env:AGENT_LEND_VERSION

$RawArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
switch ($RawArch.ToUpperInvariant()) {
    "AMD64" { $Arch = "amd64" }
    "ARM64" { $Arch = "arm64" }
    default { throw "Unsupported Windows architecture: $RawArch" }
}

if (-not $Version) {
    $Release = Invoke-RestMethod -UseBasicParsing -Uri "https://api.github.com/repos/$Repo/releases/latest" -Headers @{ "User-Agent" = "agent-lend-installer" }
    $Version = $Release.tag_name
    if (-not $Version) {
        throw "Could not determine latest release for $Repo"
    }
}

# GoReleaser strips the leading 'v' in archive filenames.
$VerNoV = $Version.TrimStart("v")
$Archive = "agent-lend_${VerNoV}_windows_${Arch}.zip"
$BaseUrl = "https://github.com/$Repo/releases/download/$Version"

$TempDir = Join-Path ([System.IO.Path]::GetTempPath()) ("agent-lend-install-" + [System.Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $TempDir -Force | Out-Null

try {
    $ArchivePath = Join-Path $TempDir $Archive
    $ChecksumsPath = Join-Path $TempDir "checksums.txt"

    Write-Host "Downloading agent-lend $Version (windows/$Arch)..."
    Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/$Archive" -OutFile $ArchivePath
    Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/checksums.txt" -OutFile $ChecksumsPath

    $ExpectedLine = Get-Content $ChecksumsPath | Where-Object { $_ -match ("^\s*[0-9a-fA-F]{64}\s+" + [regex]::Escape($Archive) + "$") } | Select-Object -First 1
    if (-not $ExpectedLine) {
        throw "Checksum entry for $Archive not found in checksums.txt"
    }
    $ExpectedHash = ($ExpectedLine -split "\s+")[0].ToLowerInvariant()
    $ActualHash = (Get-FileHash -Path $ArchivePath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($ActualHash -ne $ExpectedHash) {
        throw "Checksum mismatch for $Archive (expected $ExpectedHash, got $ActualHash)"
    }

    $ExtractDir = Join-Path $TempDir "extract"
    Expand-Archive -Path $ArchivePath -DestinationPath $ExtractDir -Force

    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    $CliSrc = Join-Path $ExtractDir "agent-lend.exe"
    $CliDst = Join-Path $InstallDir "agent-lend.exe"
    $CliBackup = Join-Path $TempDir "agent-lend.exe.bak"
    $HadCli = Test-Path $CliDst
    if ($HadCli) {
        Copy-Item -Path $CliDst -Destination $CliBackup -Force
    }

    Copy-Item -Path $CliSrc -Destination $CliDst -Force
    $DaemonExe = Join-Path $ExtractDir "agent-lendd.exe"
    if (Test-Path $DaemonExe) {
        try {
            Copy-Item -Path $DaemonExe -Destination (Join-Path $InstallDir "agent-lendd.exe") -Force
        }
        catch {
            if ($HadCli) {
                Copy-Item -Path $CliBackup -Destination $CliDst -Force -ErrorAction SilentlyContinue
            } else {
                Remove-Item -Path $CliDst -Force -ErrorAction SilentlyContinue
            }
            throw "Could not replace agent-lendd.exe (it may be running); rolled back agent-lend.exe. Stop the background daemon (`agent-lend service uninstall` or stop agent-lendd) and re-run the installer."
        }
    }

    # Add install dir to User PATH permanently AND to this PowerShell session.
    $UserPath = [Environment]::GetEnvironmentVariable("Path", "User")
    $PathParts = @()
    if ($UserPath) {
        $PathParts = $UserPath -split ";" | Where-Object { $_ -ne "" }
    }
    $AlreadyInUserPath = $false
    foreach ($p in $PathParts) {
        if ($p.TrimEnd("\").Equals($InstallDir.TrimEnd("\"), [System.StringComparison]::OrdinalIgnoreCase)) {
            $AlreadyInUserPath = $true
            break
        }
    }
    if (-not $AlreadyInUserPath) {
        $NewUserPath = if ($UserPath) { "$UserPath;$InstallDir" } else { $InstallDir }
        [Environment]::SetEnvironmentVariable("Path", $NewUserPath, "User")
    }
    if (-not (($env:Path -split ";") | Where-Object { $_.TrimEnd("\").Equals($InstallDir.TrimEnd("\"), [System.StringComparison]::OrdinalIgnoreCase) })) {
        $env:Path = "$InstallDir;$env:Path"
    }

    Write-Host ""
    Write-Host "Installed agent-lend $Version to $InstallDir" -ForegroundColor Green
    Write-Host "You can run 'agent-lend' right now in this terminal (and any new terminal)."
    Write-Host ""
    Write-Host "Get started:"
    Write-Host "  Borrower: agent-lend join   (then: agent-lend use)"
    Write-Host "  Lender:   agent-lend init   (then: agent-lend invite)"
}
finally {
    Remove-Item -Path $TempDir -Recurse -Force -ErrorAction SilentlyContinue
}
