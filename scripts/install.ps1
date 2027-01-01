<#
.SYNOPSIS
    Installs the prebuilt sessiondex Windows binary from GitHub Releases.

.DESCRIPTION
    Detects Windows architecture (amd64 or arm64), downloads the matching
    sessiondex .zip archive and checksums.txt from GitHub Releases, verifies
    the SHA-256 checksum via Get-FileHash, extracts sessiondex.exe into
    %LOCALAPPDATA%\sessiondex\bin (or -InstallDir / SESSIONDEX_INSTALL_DIR),
    and idempotently adds the directory to the user PATH unless -NoModifyPath
    is specified.

.EXAMPLE
    irm https://raw.githubusercontent.com/windviki/sessiondex/main/scripts/install.ps1 | iex

.EXAMPLE
    .\scripts\install.ps1 -Version v1.0.0 -InstallDir "$env:LOCALAPPDATA\sessiondex\bin"
#>
[CmdletBinding()]
param(
    [string]$Version = $env:SESSIONDEX_VERSION,
    [string]$InstallDir = $env:SESSIONDEX_INSTALL_DIR,
    [string]$Repo = $(if ($env:SESSIONDEX_REPO) { $env:SESSIONDEX_REPO } else { "windviki/sessiondex" }),
    [switch]$NoModifyPath
)

& {
    Set-StrictMode -Version Latest
    $ErrorActionPreference = "Stop"

    # Ensure TLS 1.2+ on Windows PowerShell 5.1.
    try {
        [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    } catch {
        # Ignore on platforms where ServicePointManager is a no-op.
    }

    if (-not $NoModifyPath -and $env:SESSIONDEX_NO_MODIFY_PATH -eq "1") {
        $NoModifyPath = $true
    }

    if ([string]::IsNullOrWhiteSpace($InstallDir)) {
        $localAppData = $env:LOCALAPPDATA
        if ([string]::IsNullOrWhiteSpace($localAppData)) {
            $localAppData = Join-Path $env:USERPROFILE "AppData\Local"
        }
        $InstallDir = Join-Path $localAppData "sessiondex\bin"
    }

    function Get-TargetArch {
        $arch = $null
        try {
            $osArch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString()
            switch -Regex ($osArch) {
                '^(?i)(X64|AMD64)$' { $arch = "amd64" }
                '^(?i)Arm64$'       { $arch = "arm64" }
            }
        } catch {
            # Fallback for older .NET Framework runtimes.
        }

        if (-not $arch) {
            $envArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
            switch -Regex ($envArch) {
                '^(?i)(AMD64|X64)$' { $arch = "amd64" }
                '^(?i)ARM64$'       { $arch = "arm64" }
                default {
                    throw "Unsupported Windows architecture '$envArch'. Supported architectures: amd64, arm64."
                }
            }
        }

        return $arch
    }

    function Get-RequestHeaders {
        $headers = @{
            "User-Agent" = "sessiondex-installer"
        }
        if (-not [string]::IsNullOrWhiteSpace($env:GITHUB_TOKEN)) {
            $headers["Authorization"] = "Bearer $($env:GITHUB_TOKEN)"
        }
        return $headers
    }

    function Resolve-ReleaseTag {
        param(
            [string]$RequestedVersion,
            [string]$Repository
        )

        if (-not [string]::IsNullOrWhiteSpace($RequestedVersion) -and $RequestedVersion -ne "latest") {
            if ($RequestedVersion.StartsWith("v")) {
                return $RequestedVersion
            }
            return "v$RequestedVersion"
        }

        $headers = Get-RequestHeaders
        $apiUrl = "https://api.github.com/repos/$Repository/releases/latest"
        try {
            $release = Invoke-RestMethod -Uri $apiUrl -Headers $headers -UseBasicParsing
            if ($release -and $release.PSObject.Properties['tag_name'] -and $release.tag_name) {
                return [string]$release.tag_name
            }
        } catch {
            # Fallback to /releases/latest redirect if the API is rate-limited.
        }

        try {
            $latestUrl = "https://github.com/$Repository/releases/latest"
            $req = [System.Net.HttpWebRequest]::Create($latestUrl)
            $req.UserAgent = "sessiondex-installer"
            $req.AllowAutoRedirect = $true
            $resp = $req.GetResponse()
            try {
                $finalUri = $resp.ResponseUri.AbsoluteUri
                if ($finalUri -match '/releases/tag/([^/?#]+)$') {
                    return $Matches[1]
                }
            } finally {
                $resp.Close()
            }
        } catch {
            # Fall through to error below.
        }

        throw "Could not determine the latest release tag for '$Repository'. Specify -Version (for example: -Version v1.0.0)."
    }

    function Get-ExpectedChecksum {
        param(
            [string]$ChecksumsPath,
            [string]$ArchiveName
        )

        foreach ($line in Get-Content -Path $ChecksumsPath) {
            if ($line -match '^\s*([0-9a-fA-F]{64})\s+\*?(.+?)\s*$') {
                $hash = $Matches[1].ToLowerInvariant()
                $file = $Matches[2]
                if ($file -eq $ArchiveName) {
                    return $hash
                }
            }
        }

        throw "Checksum entry for '$ArchiveName' was not found in checksums.txt."
    }

    function Add-ToUserPath {
        param([string]$Directory)

        $normalizedTarget = $Directory.Trim().TrimEnd('\')
        $currentUserPath = [Environment]::GetEnvironmentVariable("Path", "User")
        $entries = @()
        if (-not [string]::IsNullOrWhiteSpace($currentUserPath)) {
            $entries = @($currentUserPath -split ';' | Where-Object { -not [string]::IsNullOrWhiteSpace($_) })
        }

        $alreadyInUserPath = $false
        foreach ($entry in $entries) {
            if ($entry.Trim().TrimEnd('\').Equals($normalizedTarget, [System.StringComparison]::OrdinalIgnoreCase)) {
                $alreadyInUserPath = $true
                break
            }
        }

        if (-not $alreadyInUserPath) {
            $newUserPath = if ($entries.Count -gt 0) {
                ($entries + $Directory) -join ';'
            } else {
                $Directory
            }
            [Environment]::SetEnvironmentVariable("Path", $newUserPath, "User")
            Write-Host "Added '$Directory' to your User PATH."
        } else {
            Write-Host "'$Directory' is already on your User PATH."
        }

        # Also update the current PowerShell session PATH idempotently.
        $sessionEntries = @()
        if (-not [string]::IsNullOrWhiteSpace($env:Path)) {
            $sessionEntries = @($env:Path -split ';' | Where-Object { -not [string]::IsNullOrWhiteSpace($_) })
        }
        $alreadyInSessionPath = $false
        foreach ($entry in $sessionEntries) {
            if ($entry.Trim().TrimEnd('\').Equals($normalizedTarget, [System.StringComparison]::OrdinalIgnoreCase)) {
                $alreadyInSessionPath = $true
                break
            }
        }
        if (-not $alreadyInSessionPath) {
            $env:Path = if ($env:Path) { "$Directory;$env:Path" } else { $Directory }
        }
    }

    $arch = Get-TargetArch
    $tag = Resolve-ReleaseTag -RequestedVersion $Version -Repository $Repo
    $cleanVersion = $tag -replace '^v', ''
    $archiveName = "sessiondex_${cleanVersion}_windows_${arch}.zip"
    $baseUrl = "https://github.com/$Repo/releases/download/$tag"

    $tempDir = Join-Path ([System.IO.Path]::GetTempPath()) ("sessiondex-install-" + [Guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Force -Path $tempDir | Out-Null

    try {
        $headers = Get-RequestHeaders
        $archivePath = Join-Path $tempDir $archiveName
        $checksumsPath = Join-Path $tempDir "checksums.txt"
        $extractDir = Join-Path $tempDir "extract"

        Write-Host "Installing sessiondex $tag (windows/$arch)..."
        Write-Host "Downloading $archiveName..."
        Invoke-WebRequest -Uri "$baseUrl/$archiveName" -OutFile $archivePath -Headers $headers -UseBasicParsing

        Write-Host "Downloading checksums.txt and verifying SHA-256..."
        Invoke-WebRequest -Uri "$baseUrl/checksums.txt" -OutFile $checksumsPath -Headers $headers -UseBasicParsing

        $expectedHash = Get-ExpectedChecksum -ChecksumsPath $checksumsPath -ArchiveName $archiveName
        $actualHash = (Get-FileHash -Path $archivePath -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($actualHash -ne $expectedHash) {
            throw "SHA-256 mismatch for $archiveName. Expected: $expectedHash, Actual: $actualHash"
        }
        Write-Host "Checksum verified."

        Expand-Archive -Path $archivePath -DestinationPath $extractDir -Force

        $exeSource = Get-ChildItem -Path $extractDir -Recurse -File -Filter "sessiondex.exe" | Select-Object -First 1
        if (-not $exeSource) {
            throw "sessiondex.exe was not found inside $archiveName."
        }

        New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
        $exeDest = Join-Path $InstallDir "sessiondex.exe"
        try {
            Copy-Item -Path $exeSource.FullName -Destination $exeDest -Force
        } catch {
            throw "Failed to write '$exeDest'. If sessiondex is running, run 'sessiondex stop' first and retry. Original error: $_"
        }

        if (-not $NoModifyPath) {
            Add-ToUserPath -Directory $InstallDir
        } else {
            Write-Host "Skipped modifying PATH (-NoModifyPath)."
        }

        Write-Host ""
        Write-Host "Installed sessiondex to $exeDest"
        try {
            $installedVersion = & $exeDest version 2>$null
            if ($installedVersion) {
                Write-Host "Version: $installedVersion"
            }
        } catch {
            # Non-fatal if version probe fails.
        }

        Write-Host ""
        Write-Host "Next steps:"
        Write-Host "  sessiondex scan                   # index all discovered AI agent sessions"
        Write-Host "  sessiondex search `"query`"         # full-text search across agents"
        Write-Host "  sessiondex web --open             # launch local Web UI + REST API + MCP"
        Write-Host "  sessiondex config --init          # create config.toml & enable login autostart"
    } finally {
        if (Test-Path $tempDir) {
            Remove-Item -Recurse -Force -ErrorAction SilentlyContinue $tempDir
        }
    }
}
