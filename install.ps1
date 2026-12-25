# TG-FileStreamBot installer for Windows
# Usage: irm https://filestream.bot/install.ps1 | iex

& {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $repo = 'https://github.com/EverythingSuckz/TG-FileStreamBot'

    # the real processor, also when PowerShell itself is emulated
    $cpu = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment').PROCESSOR_ARCHITECTURE
    $arch = @{ AMD64 = 'amd64'; ARM64 = 'arm64' }[$cpu]
    if (-not $arch) { throw "There is no build for this processor ($cpu)." }

    # /releases/latest leads to the newest version
    $response = [Net.WebRequest]::Create("$repo/releases/latest").GetResponse()
    $version = $response.ResponseUri.Segments[-1]
    $response.Close()
    if ($version -notlike 'v*') { throw 'Could not find the latest release.' }

    $here = (Get-Location -PSProvider FileSystem).ProviderPath
    if ($here -like "$env:windir*") { $here = $HOME }
    $dir = Join-Path $here 'FSB'
    if (Test-Path -LiteralPath (Join-Path $here 'fsb.exe')) { $dir = $here }
    $exe = Join-Path $dir 'fsb.exe'
    $settings = Join-Path $dir 'fsb.env'

    $temp = Join-Path ([IO.Path]::GetTempPath()) "fsb-$([Guid]::NewGuid())"
    New-Item -ItemType Directory $temp | Out-Null
    try {
        $name = "TG-FileStreamBot-$version-windows-$arch.zip"
        $zip = Join-Path $temp $name
        $sums = Join-Path $temp 'checksums.txt'
        Write-Host "Downloading $version for Windows $arch..."
        Invoke-WebRequest "$repo/releases/download/$version/$name" -OutFile $zip -UseBasicParsing
        Invoke-WebRequest "$repo/releases/download/$version/TG-FileStreamBot-$version-checksums.txt" -OutFile $sums -UseBasicParsing

        $line = Get-Content -LiteralPath $sums | Where-Object { $_ -like "*  $name" }
        if (-not $line -or ($line -split ' ')[0] -ne (Get-FileHash -LiteralPath $zip -Algorithm SHA256).Hash) {
            throw 'The checksum does not match, so nothing was installed. Please try again.'
        }

        Expand-Archive -LiteralPath $zip -DestinationPath $temp
        [IO.Directory]::CreateDirectory($dir) | Out-Null
        try {
            [IO.File]::Copy((Join-Path $temp 'fsb.exe'), $exe, $true)
        } catch {
            throw "Could not write $exe. If the bot is running, stop it and try again."
        }

        if (-not (Test-Path -LiteralPath $settings)) {
            $sample = Join-Path $temp 'fsb.env'
            Invoke-WebRequest "https://raw.githubusercontent.com/EverythingSuckz/TG-FileStreamBot/refs/tags/$version/fsb.sample.env" -OutFile $sample -UseBasicParsing
            [IO.File]::Copy($sample, $settings)
        }
    } finally {
        Remove-Item -LiteralPath $temp -Recurse -Force
    }

    Write-Host "Installed $version in $dir" -ForegroundColor Green
    Write-Host ''
    Write-Host 'Next steps:'
    Write-Host "  cd `"$dir`""
    Write-Host '  notepad fsb.env    # fill in your settings'
    Write-Host '  .\fsb.exe run'
}
