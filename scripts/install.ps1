# Installs veganizer on windows: downloads veganizer.exe and SHA256SUMS, checks
# one against the other, runs `<download> install`, puts the install folder on
# the user's and the session's Path and adds a Start-menu shortcut.
# $env:VEGANIZER_DL overrides where the downloads come from.
#
# Piped into iex this runs in the caller's session, so everything is inside a
# function (its preferences stay local) and a failure throws, never exits.

function Install-Veganizer {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue' # the progress bar slows downloads badly in 5.1

    $base = 'https://boxsie.co.uk/veganizer/dl'
    if ($env:VEGANIZER_DL) { $base = $env:VEGANIZER_DL }

    # a 32-bit shell on 64-bit windows names the machine in PROCESSOR_ARCHITEW6432
    $arch = $env:PROCESSOR_ARCHITEW6432
    if (-not $arch) { $arch = $env:PROCESSOR_ARCHITECTURE }
    if ($arch -ne 'AMD64') { throw "veganizer: no veganizer.exe for windows $arch" }
    $asset = 'veganizer.exe'

    # where `veganizer install` puts it
    $dir = Join-Path $env:LOCALAPPDATA 'Programs\veganizer'

    # whether a Path value already names $dir, through a %VAR% or not
    $listed = {
        param($path)
        foreach ($entry in "$path" -split ';') {
            $full = [Environment]::ExpandEnvironmentVariables($entry.Trim('"'))
            if ($full.TrimEnd('\') -eq $dir) { return $true }
        }
        $false
    }

    $tmp = Join-Path ([IO.Path]::GetTempPath()) ('veganizer-' + [Guid]::NewGuid().ToString('N'))
    $null = New-Item -ItemType Directory -Path $tmp
    try {
        foreach ($file in $asset, 'SHA256SUMS') {
            Invoke-WebRequest -UseBasicParsing -Uri "$base/$file" -OutFile (Join-Path $tmp $file)
        }

        $exe = Join-Path $tmp $asset
        $want = Get-Content -LiteralPath (Join-Path $tmp 'SHA256SUMS') | ForEach-Object {
            $hash, $name = -split $_
            if ($name -eq $asset -or $name -eq "*$asset") { $hash }
        }
        $got = (Get-FileHash -Algorithm SHA256 -LiteralPath $exe).Hash
        # -ne ignores case; no line for the asset leaves $want empty, which differs
        if ($got -ne $want) { throw "veganizer: $asset does not match SHA256SUMS; nothing installed" }

        # The session's Path comes first: `veganizer install` then reports the
        # folder as on PATH, and the next command it prints is the last thing shown.
        if (-not (& $listed $env:Path)) { $env:Path = "$env:Path".TrimEnd(';') + ";$dir" }
        # veganizer.exe is not a console program: `&` would neither wait for it nor
        # set $LASTEXITCODE.
        $p = Start-Process -FilePath $exe -ArgumentList 'install' -Wait -PassThru -NoNewWindow
        if ($p.ExitCode -ne 0) { throw "veganizer: veganizer install failed with exit code $($p.ExitCode)" }

        # The user's Path is read and written in the registry, unexpanded:
        # [Environment] would write %VAR% entries back as what they expand to.
        $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
        try {
            $path = $key.GetValue('Path', '', 'DoNotExpandEnvironmentNames')
            if (-not (& $listed $path)) {
                $kind = 'ExpandString'
                if ($key.GetValueNames() -contains 'Path') { $kind = $key.GetValueKind('Path') }
                $new = $dir
                if ($path) { $new = $path.TrimEnd(';') + ";$dir" }
                $key.SetValue('Path', $new, $kind)

                # A registry write tells no one. Setting and removing a variable
                # through [Environment] does, so new terminals see the new Path.
                $nudge = 'veganizer-' + [Guid]::NewGuid().ToString('N')
                [Environment]::SetEnvironmentVariable($nudge, '1', 'User')
                [Environment]::SetEnvironmentVariable($nudge, [NullString]::Value, 'User')
            }
        } finally {
            $key.Close()
        }

        # The Start-menu shortcut. These are properties, not a command line, so a
        # path with spaces goes in whole, with no quotes of its own.
        $target = Join-Path $dir 'veganizer.exe'
        $lnk = Join-Path ([Environment]::GetFolderPath('Programs')) 'veganizer.lnk'
        $shell = New-Object -ComObject WScript.Shell
        try {
            $shortcut = $shell.CreateShortcut($lnk)
            $shortcut.TargetPath = $target
            $shortcut.WorkingDirectory = $dir
            $shortcut.Save()
        } finally {
            $null = [Runtime.InteropServices.Marshal]::ReleaseComObject($shell)
        }
    } finally {
        Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Install-Veganizer
