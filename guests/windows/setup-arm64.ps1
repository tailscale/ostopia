# setup-arm64.ps1 is the first-boot provisioning script for Windows 11 arm64
# images (Client Pro and IoT Enterprise LTSC 2024).
#
# Called from autounattend-arm64.xml as a single FirstLogonCommand. Progress is
# written as plain ASCII lines to a small FAT status disk (the second
# virtio-blk device, smaller than 1 GB) because Windows has no inbox driver for
# QEMU's PL011 serial UART. On any step failure the script writes "FAIL: ..."
# to the status disk and shuts down immediately; the host build fails unless it
# observes the final "ALL n STEPS COMPLETE" marker and a clean shutdown.

$ErrorActionPreference = 'Stop'

# Locate or initialize the small FAT status disk (label STATUS or size < 1 GB).
$statusPath = $null
try {
    $statusVol = Get-Volume -FileSystemLabel 'STATUS' -ErrorAction SilentlyContinue | Where-Object { $_.DriveLetter } | Select-Object -First 1
    if ($null -eq $statusVol) {
        $statusDisk = Get-Disk | Where-Object { $_.Size -lt 1GB } | Select-Object -First 1
        if ($null -eq $statusDisk) {
            throw 'no status disk (disk smaller than 1 GB) found'
        }
        if ($statusDisk.PartitionStyle -eq 'RAW') {
            Initialize-Disk -Number $statusDisk.Number -PartitionStyle MBR -Confirm:$false | Out-Null
        }
        $part = Get-Partition -DiskNumber $statusDisk.Number -ErrorAction SilentlyContinue | Where-Object { $_.Type -ne 'Reserved' } | Select-Object -First 1
        if ($null -eq $part) {
            $part = New-Partition -DiskNumber $statusDisk.Number -UseMaximumSize -AssignDriveLetter
        } elseif (-not $part.DriveLetter) {
            $part | Add-PartitionAccessPath -AssignDriveLetter
            $part = Get-Partition -DiskNumber $statusDisk.Number -PartitionNumber $part.PartitionNumber
        }
        $statusVol = Get-Volume -Partition $part -ErrorAction SilentlyContinue
        if ($null -eq $statusVol -or $statusVol.FileSystemType -eq 'Unknown') {
            $statusVol = Format-Volume -Partition $part -FileSystem FAT32 -NewFileSystemLabel STATUS -Force
        }
    }
    $statusPath = Join-Path "$($statusVol.DriveLetter):" 'progress.txt'
} catch {
    Stop-Computer -Force
    exit 1
}

function Write-Status([string]$text) {
    # Force ASCII so the host's raw-byte scan matches lines cleanly.
    [System.IO.File]::AppendAllText($statusPath, "$text`r`n", [System.Text.Encoding]::ASCII)
}

$virtioRoot = $null
foreach ($d in (Get-PSDrive -PSProvider FileSystem).Root) {
    if (Test-Path (Join-Path $d 'viostor\w11\ARM64\viostor.inf')) {
        $virtioRoot = $d
        break
    }
}
Write-Status "INFO: virtioRoot=$virtioRoot"

$steps = @(
    @{ Name = 'Install VirtIO ARM64 drivers into driver store'; Action = {
        if (-not $virtioRoot) {
            Write-Status 'WARN: VirtIO ISO not found; skipping pnputil driver staging'
            return
        }
        foreach ($drv in 'viostor','vioscsi','NetKVM','vioinput','viogpudo','viorng','Balloon','vioserial') {
            $dir = Join-Path $virtioRoot "$drv\w11\ARM64"
            if (Test-Path $dir) {
                Get-ChildItem -Path $dir -Filter '*.inf' | ForEach-Object {
                    & pnputil.exe /add-driver $_.FullName /install | Out-Null
                    if ($LASTEXITCODE -notin 0, 259, 3010) {
                        throw "pnputil $($_.Name) exited with code $LASTEXITCODE"
                    }
                }
            }
        }
    }},
    @{ Name = 'Install OpenSSH Server'; Action = {
        try {
            Add-WindowsCapability -Online -Name OpenSSH.Server~~~~0.0.1.0 -ErrorAction Stop
        } catch {
            # Fall back to the official Win32-OpenSSH arm64 MSI if the
            # feature-on-demand payload is unavailable.
            $ProgressPreference = 'SilentlyContinue'
            Invoke-WebRequest 'https://github.com/PowerShell/Win32-OpenSSH/releases/download/10.4.0.0p1-Preview/OpenSSH-ARM64-v10.4.0.0.msi' -OutFile C:\openssh-install.msi
            Start-Process msiexec.exe -ArgumentList '/i','C:\openssh-install.msi','/quiet','/norestart' -Wait
            Remove-Item C:\openssh-install.msi -ErrorAction SilentlyContinue
            if (Test-Path 'C:\Program Files\OpenSSH\install-sshd.ps1') {
                & 'C:\Program Files\OpenSSH\install-sshd.ps1'
            }
        }
    }},
    @{ Name = 'Enable OpenSSH Server'; Action = {
        Start-Service sshd
        Set-Service -Name sshd -StartupType Automatic
    }},
    @{ Name = 'Configure SSH default shell'; Action = {
        New-ItemProperty -Path 'HKLM:\SOFTWARE\OpenSSH' -Name DefaultShell `
            -Value 'C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe' `
            -PropertyType String -Force
    }},
    @{ Name = 'Open firewall for SSH'; Action = {
        if (Get-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -ErrorAction SilentlyContinue) {
            Set-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -Profile Any -Enabled True
        } else {
            New-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -DisplayName 'OpenSSH Server (sshd)' `
                -Enabled True -Profile Any -Direction Inbound -Protocol TCP -Action Allow -LocalPort 22
        }
    }},
    @{ Name = 'Disable Windows Defender real-time scanning'; Action = {
        # Real-time scanning slows CI file creation significantly. Treat
        # failure as non-fatal in case Tamper Protection blocks the edit.
        try {
            Set-MpPreference -DisableRealtimeMonitoring $true
        } catch {
            Write-Status "WARN: Set-MpPreference failed: $($_.Exception.Message)"
        }
    }},
    @{ Name = 'Install Git for Windows (arm64)'; Action = {
        $ProgressPreference = 'SilentlyContinue'
        Invoke-WebRequest 'https://github.com/git-for-windows/git/releases/download/v2.49.0.windows.1/Git-2.49.0-arm64.exe' -OutFile C:\git-install.exe
        Start-Process C:\git-install.exe -ArgumentList '/VERYSILENT','/NORESTART','/NOCANCEL','/SP-','/CLOSEAPPLICATIONS','/RESTARTAPPLICATIONS','/COMPONENTS=icons,ext\reg\shellhere,assoc,assoc_sh','/GitOnlyOnPath' -Wait
        Remove-Item C:\git-install.exe -ErrorAction SilentlyContinue
    }},
    @{ Name = 'Install PowerShell Core (arm64)'; Action = {
        $ProgressPreference = 'SilentlyContinue'
        Invoke-WebRequest 'https://github.com/PowerShell/PowerShell/releases/download/v7.6.0/PowerShell-7.6.0-win-arm64.msi' -OutFile C:\pwsh-install.msi
        Start-Process msiexec.exe -ArgumentList '/i','C:\pwsh-install.msi','/quiet','ADD_EXPLORER_CONTEXT_MENU_OPENPOWERSHELL=1','ADD_FILE_CONTEXT_MENU_RUNPOWERSHELL=1','ENABLE_PSREMOTING=0','REGISTER_MANIFEST=1','USE_MU=0','ENABLE_MU=0','ADD_PATH=1' -Wait
        Remove-Item C:\pwsh-install.msi -ErrorAction SilentlyContinue
    }},
    @{ Name = 'Set SSH shell to pwsh'; Action = {
        $pwsh = Join-Path $Env:ProgramFiles 'PowerShell\*\pwsh.exe' -Resolve -ErrorAction SilentlyContinue
        if ($pwsh) {
            New-ItemProperty -Path 'HKLM:\SOFTWARE\OpenSSH' -Name DefaultShell -Value $pwsh -PropertyType String -Force
            Restart-Service sshd
        }
    }},
    @{ Name = 'Install cigocacher'; Action = {
        New-Item -Path 'C:\tsci\bin' -ItemType Directory -Force | Out-Null
        $src = $null
        foreach ($d in (Get-PSDrive -PSProvider FileSystem).Root) {
            $p = Join-Path $d 'cigocacher.exe'
            if (Test-Path $p) { $src = $p; break }
        }
        if (-not $src) { throw 'cigocacher.exe not found on any drive' }
        Copy-Item $src 'C:\tsci\bin\cigocacher.exe' -Force
        $machinePath = [Environment]::GetEnvironmentVariable('PATH', 'Machine')
        if ($machinePath -notlike '*C:\tsci\bin*') {
            [Environment]::SetEnvironmentVariable('PATH', "$machinePath;C:\tsci\bin", 'Machine')
        }
        [Environment]::SetEnvironmentVariable('GOCACHEPROG', 'C:\tsci\bin\cigocacher.exe --cigocached-url=http://169.254.169.254:31364', 'Machine')
    }},
    @{ Name = 'Configure UEFI, Nitro, power, and RDP settings'; Action = {
        # Keep the desktop alive and reachable for interactive VNC sessions.
        powercfg /change standby-timeout-ac 0
        powercfg /change standby-timeout-dc 0
        powercfg /change monitor-timeout-ac 0
        powercfg /change monitor-timeout-dc 0
        powercfg /change hibernate-timeout-ac 0
        powercfg /change hibernate-timeout-dc 0
        powercfg /hibernate off

        # Tune TCP and boot settings for fast unattended boots on thv-kvm and
        # AWS Nitro Sandboxes.
        Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Services\Tcpip\Parameters' -Name 'InitialRetransmissionInterval' -Value 500 -Type DWord -Force
        Get-NetIPInterface -AddressFamily IPv4 -ErrorAction SilentlyContinue | Set-NetIPInterface -DadTransmits 0 -ErrorAction SilentlyContinue
        & bcdedit.exe /set '{default}' recoveryenabled no | Out-Null
        & bcdedit.exe /set '{default}' bootstatuspolicy IgnoreAllFailures | Out-Null
        & bcdedit.exe /timeout 0 | Out-Null
        & bcdedit.exe /ems '{default}' on | Out-Null
        & bcdedit.exe /emssettings EMSPORT:1 EMSBAUDRATE:115200 | Out-Null
        & bcdedit.exe /set '{bootmgr}' bootems yes | Out-Null

        # Enable Remote Desktop for interactive bridged sessions.
        Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\Terminal Server' -Name fDenyTSConnections -Value 0
        Enable-NetFirewallRule -DisplayGroup 'Remote Desktop' -ErrorAction SilentlyContinue

        # Clear cached display modes recorded during QEMU build boots so
        # BasicDisplay.sys adopts whatever UEFI GOP resolution the VMM offers.
        Remove-Item 'HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers\Configuration\*' -Recurse -Force -ErrorAction SilentlyContinue
    }}
)

for ($i = 0; $i -lt $steps.Count; $i++) {
    $n = $i + 1
    $total = $steps.Count
    Write-Status "STEP $n/$total BEGIN: $($steps[$i].Name)"
    try {
        & $steps[$i].Action
        Write-Status "STEP $n/$total OK: $($steps[$i].Name)"
    } catch {
        Write-Status "FAIL: step $n ($($steps[$i].Name)): $($_.Exception.Message)"
        Stop-Computer -Force
        exit 1
    }
}

Write-Status "ALL $($steps.Count) STEPS COMPLETE"
Stop-Computer -Force
