# setup.ps1 is the first-boot provisioning script for the Windows Server CI image (2022 or 2025).
#
# Called from autounattend.xml as a single FirstLogonCommand. Each step
# logs progress to COM1 (serial port) where the build driver (build.go)
# reads it. If any step fails, the error is logged to COM1 and the VM
# shuts down immediately. The build driver fails unless it saw the final
# "ALL n STEPS COMPLETE" line.

$ErrorActionPreference = 'Stop'

$serial = [System.IO.Ports.SerialPort]::new('COM1', 9600)
$serial.Open()

# Find the VirtIO driver ISO (contains guest-agent MSI).
# During windowsPE it's E:, but after OOBE reboot drive letters may shift.
$virtioRoot = $null
foreach ($d in (Get-PSDrive -PSProvider FileSystem).Root) {
    if (Test-Path (Join-Path $d 'guest-agent\qemu-ga-x86_64.msi')) {
        $virtioRoot = $d
        break
    }
}
if (-not $virtioRoot) {
    $serial.WriteLine("FAIL: VirtIO ISO not found on any drive")
    $serial.Close()
    Stop-Computer -Force
    exit 1
}
$serial.WriteLine("VirtIO ISO found at $virtioRoot")

$isNitro = $false
foreach ($d in (Get-PSDrive -PSProvider FileSystem).Root) {
    if (Test-Path (Join-Path $d 'nitro.txt')) {
        $isNitro = $true
        break
    }
}
if ($isNitro) {
    $serial.WriteLine("Building image in Nitro Sandbox mode (GPT/UEFI)")
}

# MSYS2 provides the MinGW GCC toolchains that cgo uses. The installer and
# packages match deploy/packer/buildkite-windows/scripts/build-init.ps1.
$msysInstaller = 'https://github.com/msys2/msys2-installer/releases/download/2025-12-13/msys2-base-x86_64-20251213.sfx.exe'
$msysSHA256 = '99f2fee9a7b1c344600ac97347e7be23a1f802d8d843b339ec7473a8ed8d49a6'
$msysPath = 'C:\msys64'

# Add-MachinePath adds $NewEntry to the machine-level PATH, at the front if
# $Prepend is set.
function Add-MachinePath {
    param (
        [Parameter(Mandatory = $true)]
        [string]$NewEntry,
        [switch]$Prepend = $false
    )
    $path = [Environment]::GetEnvironmentVariable('PATH', 'Machine')
    if ($path -like "*$NewEntry*") {
        return
    }
    if ($Prepend) {
        $path = $NewEntry, $path -join ';'
    } else {
        $path = $path, $NewEntry -join ';'
    }
    [Environment]::SetEnvironmentVariable('PATH', $path, 'Machine')
}

# Invoke-MSYS2 runs $Command in an MSYS2 login shell and throws if it fails.
function Invoke-MSYS2 {
    param ([string]$Command)
    & (Join-Path $msysPath 'usr\bin\bash.exe') -lc $Command
    if ($LASTEXITCODE -ne 0) {
        throw "MSYS2 command '$Command' exited with code $LASTEXITCODE"
    }
}

$steps = @(
    @{ Name = 'Install OpenSSH Server';       Action = { Add-WindowsCapability -Online -Name OpenSSH.Server~~~~0.0.1.0 } },
    @{ Name = 'Install OpenSSH Client';       Action = { Add-WindowsCapability -Online -Name OpenSSH.Client~~~~0.0.1.0 } },
    @{ Name = 'Enable OpenSSH Server';        Action = { Start-Service sshd; Set-Service -Name sshd -StartupType Automatic } },
    @{ Name = 'Configure SSH default shell';  Action = {
        New-ItemProperty -Path 'HKLM:\SOFTWARE\OpenSSH' -Name DefaultShell `
            -Value 'C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe' `
            -PropertyType String -Force
    }},
    @{ Name = 'Open firewall for SSH';        Action = {
        # Server 2025 ships this rule for the Private profile only, but our
        # NICs are on the Public profile, so widen it to every profile.
        if (Get-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -ErrorAction SilentlyContinue) {
            Set-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -Profile Any -Enabled True
        } else {
            New-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -DisplayName 'OpenSSH Server (sshd)' `
                -Enabled True -Profile Any -Direction Inbound -Protocol TCP -Action Allow -LocalPort 22
        }
    }},
    @{ Name = 'Restart sshd';                 Action = { Restart-Service sshd } },
    @{ Name = 'Remove Windows Defender';      Action = {
        # Real-time scanning of every new file makes CI file creation about
        # 10x slower (54s vs 5s to extract the Go toolchain) and protects
        # nothing in a throwaway VM. Turn it off now so the installs below
        # are fast too; the feature removal takes effect at the next boot.
        Set-MpPreference -DisableRealtimeMonitoring $true
        $r = Uninstall-WindowsFeature -Name Windows-Defender
        if (-not $r.Success) {
            throw "Uninstall-WindowsFeature Windows-Defender failed: $($r.ExitCode)"
        }
    }},
    @{ Name = 'Install Git for Windows';      Action = {
        $ProgressPreference = 'SilentlyContinue'
        Invoke-WebRequest 'https://github.com/git-for-windows/git/releases/download/v2.49.0.windows.1/Git-2.49.0-64-bit.exe' -OutFile C:\git-install.exe
        Start-Process C:\git-install.exe -ArgumentList '/VERYSILENT','/NORESTART','/NOCANCEL','/SP-','/CLOSEAPPLICATIONS','/RESTARTAPPLICATIONS','/COMPONENTS=icons,ext\reg\shellhere,assoc,assoc_sh','/GitOnlyOnPath' -Wait
        Remove-Item C:\git-install.exe -ErrorAction SilentlyContinue
    }},
    @{ Name = 'Install PowerShell Core';      Action = {
        $ProgressPreference = 'SilentlyContinue'
        Invoke-WebRequest 'https://github.com/PowerShell/PowerShell/releases/download/v7.6.0/PowerShell-7.6.0-win-x64.msi' -OutFile C:\pwsh-install.msi
        Start-Process msiexec.exe -ArgumentList '/i','C:\pwsh-install.msi','/quiet','ADD_EXPLORER_CONTEXT_MENU_OPENPOWERSHELL=1','ADD_FILE_CONTEXT_MENU_RUNPOWERSHELL=1','ENABLE_PSREMOTING=0','REGISTER_MANIFEST=1','USE_MU=0','ENABLE_MU=0','ADD_PATH=1' -Wait
        Remove-Item C:\pwsh-install.msi -ErrorAction SilentlyContinue
    }},
    @{ Name = 'Set SSH shell to pwsh';        Action = {
        $pwsh = Join-Path $Env:ProgramFiles 'PowerShell\*\pwsh.exe' -Resolve -ErrorAction SilentlyContinue
        if ($pwsh) {
            New-ItemProperty -Path 'HKLM:\SOFTWARE\OpenSSH' -Name DefaultShell -Value $pwsh -PropertyType String -Force
            Restart-Service sshd
        }
    }},
    @{ Name = 'Install WinFSP';              Action = {
        $ProgressPreference = 'SilentlyContinue'
        Invoke-WebRequest 'https://github.com/winfsp/winfsp/releases/download/v2.1/winfsp-2.1.25156.msi' -OutFile C:\winfsp-install.msi
        Start-Process msiexec.exe -ArgumentList '/i','C:\winfsp-install.msi','/quiet','/norestart' -Wait
        Remove-Item C:\winfsp-install.msi -ErrorAction SilentlyContinue
    }},
    @{ Name = 'Install QEMU Guest Agent';    Action = {
        $msi = Join-Path $virtioRoot 'guest-agent\qemu-ga-x86_64.msi'
        Start-Process msiexec.exe -ArgumentList '/i',$msi,'/quiet','/norestart' -Wait
    }},
    @{ Name = 'Install cigocacher and gomodfs'; Action = {
        # cigocacher.exe and gomodfs.exe ship on the answer ISO next to this
        # script. Install them to a stable path. ciguestlet starts gomodfs to
        # mount the Go module cache. Bake the machine-level GOCACHEPROG so
        # guest Go builds use the in-guest IMDS gocached proxy served by
        # ciguestlet (which injects the cigocached auth token, so none is set
        # here).
        $answerRoot = $null
        foreach ($d in (Get-PSDrive -PSProvider FileSystem).Root) {
            if (Test-Path (Join-Path $d 'cigocacher.exe')) {
                $answerRoot = $d
                break
            }
        }
        if (-not $answerRoot) {
            throw "cigocacher.exe not found on any drive"
        }
        New-Item -ItemType Directory -Force -Path 'C:\tsci\bin' | Out-Null
        Copy-Item (Join-Path $answerRoot 'cigocacher.exe') 'C:\tsci\bin\cigocacher.exe' -Force
        Copy-Item (Join-Path $answerRoot 'gomodfs.exe') 'C:\tsci\bin\gomodfs.exe' -Force
        [Environment]::SetEnvironmentVariable(
            'GOCACHEPROG',
            'C:\tsci\bin\cigocacher.exe --cigocached-url=http://169.254.169.254:31364',
            'Machine')
    }},
    @{ Name = 'Install MSYS2';               Action = {
        $ProgressPreference = 'SilentlyContinue'
        $installer = 'C:\msys2-installer.exe'
        Invoke-WebRequest $msysInstaller -OutFile $installer
        $hash = (Get-FileHash -LiteralPath $installer -Algorithm SHA256).Hash
        if ($hash -ne $msysSHA256) {
            throw "MSYS2 installer SHA256 is $hash, want $msysSHA256"
        }
        & $installer '-y' '-oC:\'
        if ($LASTEXITCODE -ne 0) {
            throw "MSYS2 installer exited with code $LASTEXITCODE"
        }
        Remove-Item $installer -ErrorAction SilentlyContinue
    }},
    @{ Name = 'Install MinGW GCC';           Action = {
        # The first run initializes the user profile. pacman runs twice
        # because the first update may only update the MSYS2 runtime.
        Invoke-MSYS2 'echo'
        Invoke-MSYS2 'pacman --noconfirm -Syuu'
        Invoke-MSYS2 'pacman --noconfirm -Syuu'
        Invoke-MSYS2 'pacman --noconfirm -S --needed mingw-w64-i686-gcc mingw-w64-x86_64-gcc'
        Add-MachinePath -NewEntry (Join-Path $msysPath 'mingw32\bin') -Prepend
        Add-MachinePath -NewEntry (Join-Path $msysPath 'mingw64\bin') -Prepend
    }},
    @{ Name = 'Install GitHub Actions runner'; Action = {
        # The latest release at image build time; the image is rebuilt weekly
        # to keep it fresh. ciguestlet configures and starts it; see
        # cmd/ciguestlet/windows_runner.go.
        $ProgressPreference = 'SilentlyContinue'
        $rel = Invoke-RestMethod 'https://api.github.com/repos/actions/runner/releases/latest'
        $name = "actions-runner-win-x64-$($rel.tag_name.TrimStart('v')).zip"
        $asset = $rel.assets | Where-Object { $_.name -eq $name }
        if (-not $asset) {
            throw "runner release $($rel.tag_name) has no asset $name"
        }
        # GitHub records each release asset's SHA-256 digest at upload.
        if ($asset.digest -notmatch '^sha256:([0-9a-f]{64})$') {
            throw "asset $name has digest '$($asset.digest)', want sha256:<hex>"
        }
        $want = $Matches[1]
        $zip = 'C:\actions-runner.zip'
        Invoke-WebRequest $asset.browser_download_url -OutFile $zip
        $hash = (Get-FileHash -LiteralPath $zip -Algorithm SHA256).Hash
        if ($hash -ne $want) {
            throw "$name SHA256 is $hash, want $want"
        }
        Add-Type -AssemblyName System.IO.Compression.FileSystem
        [System.IO.Compression.ZipFile]::ExtractToDirectory($zip, 'C:\actions-runner')
        Remove-Item $zip
    }},
    @{ Name = 'Configure Nitro Sandbox GPT/UEFI and S4 resume settings'; Action = {
        if (-not $isNitro) {
            return
        }
        $virtioOS = if ((Get-CimInstance Win32_OperatingSystem).Caption -like '*2025*') { '2k25' } else { '2k22' }
        foreach ($drv in 'viogpudo','vioinput','viorng','vioscsi','viostor') {
            $inf = Join-Path $virtioRoot "$drv\$virtioOS\amd64\$drv.inf"
            if (Test-Path $inf) {
                & pnputil.exe /add-driver $inf | Out-Null
                if ($LASTEXITCODE -notin 0, 259, 3010) {
                    throw "pnputil $drv exited with code $LASTEXITCODE"
                }
            }
        }
        Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Services\Tcpip\Parameters' -Name 'InitialRetransmissionInterval' -Value 500 -Type DWord -Force
        Get-NetIPInterface -AddressFamily IPv4 -ErrorAction SilentlyContinue | Set-NetIPInterface -DadTransmits 0 -ErrorAction SilentlyContinue
        Set-NetFirewallProfile -All -Enabled False

        & w32tm.exe /config /manualpeerlist:169.254.169.123,0x8 /syncfromflags:manual /update | Out-Null
        Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Services\W32Time\Config' -Name MaxAllowedPhaseOffset -Value 0 -Force
        New-Item -ItemType Directory -Force -Path 'C:\tsci\nitro' | Out-Null
        Set-Content -Encoding ascii -Path 'C:\tsci\nitro\resync.cmd' -Value "@echo off`r`nfor /l %%i in (1,1,30) do (`r`n  w32tm /resync /force >nul && exit /b 0`r`n  ping -n 2 127.0.0.1 >nul`r`n)`r`nexit /b 1`r`n"
        & schtasks.exe /create /f /tn NitroResyncOnResume /ru SYSTEM /tr 'C:\tsci\nitro\resync.cmd' /sc onevent /ec System /mo "*[System[Provider[@Name='Microsoft-Windows-Kernel-Power'] and EventID=107]]" | Out-Null
        if ($LASTEXITCODE -ne 0) {
            throw "schtasks NitroResyncOnResume exited with code $LASTEXITCODE"
        }

        & mbr2gpt.exe /convert /disk:0 /allowFullOS | Out-Null
        if ($LASTEXITCODE -ne 0) {
            throw "mbr2gpt exited with code $LASTEXITCODE"
        }
        & bcdedit.exe /ems '{default}' on | Out-Null
        & bcdedit.exe /emssettings EMSPORT:1 EMSBAUDRATE:115200 | Out-Null
        & bcdedit.exe /set '{bootmgr}' bootems yes | Out-Null
        & bcdedit.exe /set '{default}' recoveryenabled no | Out-Null
        & bcdedit.exe /set '{default}' bootstatuspolicy IgnoreAllFailures | Out-Null
        & bcdedit.exe /timeout 0 | Out-Null
    }},
    @{ Name = 'Mark complete and shut down';  Action = {
        # Clear cached display modes recorded during QEMU build boots so
        # BasicDisplay.sys adopts whatever UEFI GOP resolution the VMM offers.
        Remove-Item 'HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers\Configuration\*' -Recurse -Force -ErrorAction SilentlyContinue
        New-Item -Path C:\oobe-complete.txt -ItemType File -Value (Get-Date -Format o) -Force
    }}
)

$total = $steps.Count
for ($i = 0; $i -lt $total; $i++) {
    $step = $steps[$i]
    $num = $i + 1
    $serial.WriteLine("STEP $num/$total`: $($step.Name)...")
    try {
        & $step.Action
        $serial.WriteLine("STEP $num/$total`: $($step.Name) done.")
    } catch {
        $serial.WriteLine("FAIL $num/$total`: $($step.Name): $_")
        $serial.Close()
        Stop-Computer -Force
        exit 1
    }
}

$serial.WriteLine("ALL $total STEPS COMPLETE")
$serial.Close()
Stop-Computer -Force
