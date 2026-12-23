# Installs synonym on Windows, or updates it:
#
#   irm https://github.com/TheSorry404/synonym/releases/latest/download/install.ps1 | iex
#
# It installs one file, syn.exe, into %LOCALAPPDATA%\Programs\synonym and adds that
# folder to your PATH. Nothing else is changed, and it needs no administrator.
#
# To change where it goes or where it comes from, such as a mirror you trust or an
# older version, set one of these first:
#
#   $env:SYNONYM_INSTALL_DIR = 'D:\Tools'
#   $env:SYNONYM_DOWNLOAD_URL = 'https://github.com/TheSorry404/synonym/releases/download/v0.1.1'

# A block, so that no variables or settings stay behind in the window it runs in.
& {
    $ErrorActionPreference = 'Stop'
    # The PowerShell that comes with Windows is many times slower at downloading while
    # it shows the progress.
    if ($PSVersionTable.PSVersion.Major -lt 6) { $ProgressPreference = 'SilentlyContinue' }

    $from = $env:SYNONYM_DOWNLOAD_URL
    if (-not $from) { $from = 'https://github.com/TheSorry404/synonym/releases/latest/download' }
    $dir = $env:SYNONYM_INSTALL_DIR
    if (-not $dir) { $dir = Join-Path $env:LOCALAPPDATA 'Programs\synonym' }
    $dir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($dir).TrimEnd('\')

    # The window may run in an emulator, so this asks Windows and not the process.
    $cpu = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment').PROCESSOR_ARCHITECTURE
    if ($cpu -notin 'AMD64', 'ARM64') { throw "There is no ready-made syn for $cpu processors." }
    $name = "synonym-windows-$($cpu.ToLower())"

    $tmp = Join-Path ([IO.Path]::GetTempPath()) "synonym-$([Guid]::NewGuid())"
    New-Item -ItemType Directory $tmp | Out-Null
    try {
        Write-Host "Downloading synonym for windows/$($cpu.ToLower())"
        Invoke-WebRequest "$from/SHA256SUMS" -OutFile "$tmp\SHA256SUMS" -UseBasicParsing
        Invoke-WebRequest "$from/$name.zip" -OutFile "$tmp\$name.zip" -UseBasicParsing
        # .NET is always there. Get-FileHash is not, if this window was opened by another
        # version of PowerShell.
        $hash = [Security.Cryptography.SHA256]::Create().ComputeHash([IO.File]::ReadAllBytes("$tmp\$name.zip"))
        $sum = [BitConverter]::ToString($hash).Replace('-', '')
        if (-not (Select-String "$sum  $name.zip" "$tmp\SHA256SUMS" -SimpleMatch -Quiet)) {
            throw 'The download is damaged. Please try again.'
        }
        Add-Type -AssemblyName System.IO.Compression.FileSystem
        [IO.Compression.ZipFile]::ExtractToDirectory("$tmp\$name.zip", $tmp)

        # A program that is running cannot be overwritten, but it can be renamed. What
        # is left of it goes with the next update.
        New-Item -ItemType Directory $dir -Force | Out-Null
        Copy-Item "$tmp\$name\syn.exe" "$dir\syn-new.exe" -Force
        Remove-Item "$dir\syn-old-*.exe" -ErrorAction SilentlyContinue
        if (Test-Path "$dir\syn.exe") { Move-Item "$dir\syn.exe" "$dir\syn-old-$(Get-Random).exe" }
        Move-Item "$dir\syn-new.exe" "$dir\syn.exe"
        Remove-Item "$dir\syn-old-*.exe" -ErrorAction SilentlyContinue
    } finally {
        Remove-Item $tmp -Recurse -Force
    }
    $version = & "$dir\syn.exe" version
    if ($LASTEXITCODE) { throw "$dir\syn.exe does not run on this machine." }
    Write-Host "Installed $version as $dir\syn.exe"

    # The registry has the PATH as it was written, with names such as %USERPROFILE%
    # in it. [Environment] would replace them for good.
    $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
    $path = [string]$key.GetValue('Path', '', 'DoNotExpandEnvironmentNames')
    $folders = [Environment]::ExpandEnvironmentVariables($path).Split(';') | ForEach-Object { $_.TrimEnd('\') }
    if ($folders -notcontains $dir) {
        $kind = if ($path) { $key.GetValueKind('Path') } else { 'ExpandString' }
        $key.SetValue('Path', "$($path.TrimEnd(';'));$dir".TrimStart(';'), $kind)
        # Setting a variable this way also tells running programs, such as the taskbar,
        # to read them all again. Otherwise new windows would not know the folder.
        [Environment]::SetEnvironmentVariable('SYNONYM_INSTALLER', '1', 'User')
        [Environment]::SetEnvironmentVariable('SYNONYM_INSTALLER', [NullString]::Value, 'User')
        Write-Host "Added $dir to your PATH. syn works in this window and in all new ones."
    }
    $key.Close()
    if (($env:Path.Split(';') | ForEach-Object { $_.TrimEnd('\') }) -notcontains $dir) { $env:Path += ";$dir" }
    $first = (Get-Command syn -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source
    if ($first -ne "$dir\syn.exe") {
        Write-Host "But typing syn starts a different program, which comes first on your PATH: $first"
    }
}
