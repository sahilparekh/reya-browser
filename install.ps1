# Reya Browser installer for Windows.
#
#   irm https://raw.githubusercontent.com/sahilparekh/reya-browser/main/install.ps1 | iex
#   & ([scriptblock]::Create((irm .../install.ps1))) -Version v0.1.0 -Dir $env:LOCALAPPDATA\Programs\reya-browser
#
# Downloads the release zip for this architecture from GitHub Releases, verifies its SHA-256
# against checksums.txt, installs reya-browser.exe into %LOCALAPPDATA%\Programs\reya-browser
# and adds that folder to your user PATH. Nothing else on the system is changed, and no
# administrator rights are needed. The install folder is given an access list that admits only
# you, SYSTEM and Administrators (a scheduled task runs the binary from there, so nobody else may
# be able to replace it); an existing folder that belongs to someone else is refused.
#
# Environment: REYA_BROWSER_VERSION, REYA_BROWSER_INSTALL_DIR, REYA_BROWSER_REPO

param(
    [string]$Version = $(if ($env:REYA_BROWSER_VERSION) { $env:REYA_BROWSER_VERSION } else { 'latest' }),
    [string]$Dir = $env:REYA_BROWSER_INSTALL_DIR,
    [switch]$Help
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue' # Invoke-WebRequest is far slower with the progress bar

$Repo = if ($env:REYA_BROWSER_REPO) { $env:REYA_BROWSER_REPO } else { 'sahilparekh/reya-browser' }
$Bin = 'reya-browser.exe'

# Errors are thrown, not exit codes: `irm ... | iex` runs this in the caller's own session,
# which exit would close.
function Fail([string]$msg) {
    throw "install.ps1: error: $msg"
}

if ($Help) {
    Write-Output @"
Install Reya Browser.

Options:
  -Version VERSION   release tag to install (default: latest), e.g. v0.1.0
  -Dir DIR           install directory (default: %LOCALAPPDATA%\Programs\reya-browser)
  -Help              show this help

Environment: REYA_BROWSER_VERSION, REYA_BROWSER_INSTALL_DIR, REYA_BROWSER_REPO
"@
    return
}

if ($Repo -notmatch '^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$') {
    Fail "REYA_BROWSER_REPO must be owner/name, got '$Repo'"
}

# Windows PowerShell 5.1 may not offer TLS 1.2 by default; GitHub requires it.
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

# The OS architecture, not this PowerShell's: an x64 PowerShell on an Arm64 machine still gets
# the native build.
$osArch = $null
try { $osArch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString() } catch { }
if (-not $osArch) {
    $osArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
}
switch -Regex ($osArch) {
    '^(X64|AMD64)$' { $Arch = 'amd64' }
    '^(Arm64|ARM64)$' { $Arch = 'arm64' }
    default { Fail "unsupported architecture $osArch" }
}

if ($Version -eq 'latest') {
    try {
        $r = Invoke-WebRequest -UseBasicParsing -Uri "https://github.com/$Repo/releases/latest"
    } catch {
        Fail "could not reach GitHub to find the latest release: $($_.Exception.Message)"
    }
    # Windows PowerShell 5.1 and PowerShell 7 report the final URL differently.
    $final = $null
    if ($r.BaseResponse.ResponseUri) { $final = $r.BaseResponse.ResponseUri.AbsoluteUri }
    elseif ($r.BaseResponse.RequestMessage) { $final = $r.BaseResponse.RequestMessage.RequestUri.AbsoluteUri }
    $Version = ($final -split '/')[-1]
    if ($Version -notmatch '^v') { Fail "no published release found for $Repo" }
}
if ($Version -notmatch '^v') { $Version = "v$Version" }
if ($Version -notmatch '^v[0-9A-Za-z.+-]+$') { Fail "'$Version' is not a release tag" }
$Num = $Version.Substring(1)

$Archive = "reya-browser_${Num}_windows_${Arch}.zip"
$Base = "https://github.com/$Repo/releases/download/$Version"

$Tmp = Join-Path ([System.IO.Path]::GetTempPath()) ("reya-browser-" + [System.Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $Tmp | Out-Null
try {
    Write-Output "Downloading reya-browser $Version for windows/$Arch..."
    $zip = Join-Path $Tmp $Archive
    $sums = Join-Path $Tmp 'checksums.txt'
    try { Invoke-WebRequest -UseBasicParsing -Uri "$Base/$Archive" -OutFile $zip } catch { Fail "download failed: $Base/$Archive" }
    try { Invoke-WebRequest -UseBasicParsing -Uri "$Base/checksums.txt" -OutFile $sums } catch { Fail "download failed: $Base/checksums.txt" }

    # checksums.txt lines are "<sha256>  <file>" (or "<sha256> *<file>").
    $want = $null
    foreach ($line in Get-Content -LiteralPath $sums) {
        $f = $line -split '\s+', 2
        if ($f.Count -eq 2 -and ($f[1] -eq $Archive -or $f[1] -eq "*$Archive")) {
            if ($want) { Fail "$Archive is listed twice in checksums.txt" }
            $want = $f[0].ToLowerInvariant()
        }
    }
    if (-not $want -or $want -notmatch '^[0-9a-f]{64}$') { Fail "$Archive is not listed in checksums.txt" }
    $got = (Get-FileHash -Algorithm SHA256 -LiteralPath $zip).Hash.ToLowerInvariant()
    if ($got -ne $want) { Fail "checksum mismatch for $Archive (expected $want, got $got)" }

    # Only the top-level reya-browser.exe is taken out of the archive; nothing else is written.
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    $new = Join-Path $Tmp $Bin
    $za = [System.IO.Compression.ZipFile]::OpenRead($zip)
    try {
        $entries = @($za.Entries | Where-Object { $_.FullName -eq $Bin })
        if ($entries.Count -ne 1) { Fail "$Archive does not hold exactly one $Bin" }
        [System.IO.Compression.ZipFileExtensions]::ExtractToFile($entries[0], $new)
    } finally {
        $za.Dispose()
    }

    if (-not $Dir) { $Dir = Join-Path $env:LOCALAPPDATA 'Programs\reya-browser' }
    $Dir = [System.IO.Path]::GetFullPath($Dir)
    $me = [System.Security.Principal.WindowsIdentity]::GetCurrent().User
    if (Test-Path -LiteralPath $Dir) {
        $item = Get-Item -Force -LiteralPath $Dir
        if (-not $item.PSIsContainer) { Fail "$Dir exists and is not a folder" }
        if ($item.Attributes -band [System.IO.FileAttributes]::ReparsePoint) { Fail "$Dir is a link or junction; choose a real folder" }
        $owner = (Get-Acl -LiteralPath $Dir).GetOwner([System.Security.Principal.SecurityIdentifier])
        if ($owner -ne $me) {
            Fail "$Dir belongs to $($owner.Value), not to you; choose a folder of your own (default: %LOCALAPPDATA%\Programs\reya-browser)"
        }
    } else {
        New-Item -ItemType Directory -Path $Dir | Out-Null
    }
    # A protected access list: only you, SYSTEM and Administrators, inherited by what is inside.
    $acl = New-Object System.Security.AccessControl.DirectorySecurity
    $acl.SetAccessRuleProtection($true, $false)
    $inherit = [System.Security.AccessControl.InheritanceFlags]'ContainerInherit, ObjectInherit'
    $none = [System.Security.AccessControl.PropagationFlags]::None
    $allow = [System.Security.AccessControl.AccessControlType]::Allow
    $full = [System.Security.AccessControl.FileSystemRights]::FullControl
    foreach ($sid in @($me,
            (New-Object System.Security.Principal.SecurityIdentifier 'S-1-5-18'),
            (New-Object System.Security.Principal.SecurityIdentifier 'S-1-5-32-544'))) {
        $acl.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule $sid, $full, $inherit, $none, $allow))
    }
    try {
        Set-Acl -LiteralPath $Dir -AclObject $acl
    } catch {
        Fail "could not make $Dir private: $($_.Exception.Message)"
    }
    $dest = Join-Path $Dir $Bin
    # A running reya-browser.exe (the background service) cannot be overwritten but can be
    # renamed; the old one is kept as reya-browser.exe.old, as `reya-browser update` does.
    if (Test-Path -LiteralPath $dest) {
        try {
            Move-Item -Force -LiteralPath $dest -Destination "$dest.old"
        } catch {
            Fail "could not move the installed $Bin aside (is an older reya-browser.exe.old still running? stop it with ``reya-browser stop``): $($_.Exception.Message)"
        }
    }
    try {
        Move-Item -LiteralPath $new -Destination $dest
    } catch {
        if (Test-Path -LiteralPath "$dest.old") { Move-Item -Force -LiteralPath "$dest.old" -Destination $dest }
        Fail "could not write ${dest}: $($_.Exception.Message)"
    }

    $installed = & $dest version 2>$null
    if (-not $installed) { $installed = "reya-browser $Version" }
    Write-Output "Installed $installed to $dest"

    # Add the folder to the user PATH (not the machine's), once. The value is read and written
    # unexpanded (REG_EXPAND_SZ), so entries such as %USERPROFILE%\bin survive.
    $envKey = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
    if (-not $envKey) { $envKey = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment') }
    try {
        $userPath = [string]$envKey.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        $parts = @()
        if ($userPath) { $parts = @($userPath -split ';' | Where-Object { $_ -ne '' }) }
        $binDir = $Dir.TrimEnd('\')
        $present = $parts | Where-Object {
            $_.TrimEnd('\') -ieq $binDir -or [Environment]::ExpandEnvironmentVariables($_).TrimEnd('\') -ieq $binDir
        }
        if (-not $present) {
            $envKey.SetValue('Path', (($parts + $binDir) -join ';'), [Microsoft.Win32.RegistryValueKind]::ExpandString)
            $env:Path = "$env:Path;$binDir"
            # Tell running programs (Explorer, new terminals) that the environment changed.
            if (-not ('ReyaBrowserInstall.Env' -as [type])) {
                Add-Type -Namespace ReyaBrowserInstall -Name Env -MemberDefinition @'
[DllImport("user32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
public static extern IntPtr SendMessageTimeout(IntPtr hWnd, uint Msg, UIntPtr wParam, string lParam, uint fuFlags, uint uTimeout, out UIntPtr lpdwResult);
'@
            }
            $result = [UIntPtr]::Zero
            [void][ReyaBrowserInstall.Env]::SendMessageTimeout([IntPtr]0xffff, 0x1A, [UIntPtr]::Zero, 'Environment', 2, 5000, [ref]$result)
            Write-Output ""
            Write-Output "Added $binDir to your user PATH; open a new terminal for other windows to see it."
        }
    } finally {
        $envKey.Close()
    }

    Write-Output ""
    Write-Output "Next steps:"
    Write-Output "  reya-browser doctor"
    Write-Output "  claude mcp add reya-browser -- reya-browser mcp"
    Write-Output ""
    Write-Output "To add it to every MCP client on this machine (Claude, Codex, Cursor, VS Code...), run:"
    Write-Output "  & `"$dest`" setup"
} finally {
    Remove-Item -Recurse -Force -LiteralPath $Tmp -ErrorAction SilentlyContinue
}
