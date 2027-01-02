# setup-win10.ps1 is the first-boot provisioning script for Windows 10 Pro
# (22H2, amd64) UEFI CI images.
#
# Called from autounattend-win10.xml as a single FirstLogonCommand. Progress is
# written to COM1 where the Go build driver reads it. On any step failure the
# error is logged to COM1 and the VM shuts down immediately.

$ErrorActionPreference = 'Stop'

$serial = [System.IO.Ports.SerialPort]::new('COM1', 9600)
$serial.Open()

$buildNum = [int](Get-CimInstance Win32_OperatingSystem).BuildNumber
$virtioOS = if ($buildNum -ge 22000) { 'w11' } else { 'w10' }

$virtioRoot = $null
foreach ($d in (Get-PSDrive -PSProvider FileSystem).Root) {
    if (Test-Path (Join-Path $d "viostor\$virtioOS\amd64\viostor.inf")) {
        $virtioRoot = $d
        break
    }
}
$serial.WriteLine("INFO: buildNum=$buildNum virtioOS=$virtioOS virtioRoot=$virtioRoot")

# Windows 10 22H2 PowerShell 5.1 defaults to TLS 1.0/1.1 unless TLS 1.2 is enabled.
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

$steps = @(
    @{ Name = 'Install VirtIO amd64 drivers into driver store'; Action = {
        if (-not $virtioRoot) {
            $serial.WriteLine('WARN: VirtIO ISO not found; skipping pnputil staging')
            return
        }
        foreach ($drv in 'viostor','vioscsi','NetKVM','vioinput','viogpudo','viorng','Balloon','vioserial') {
            $dir = Join-Path $virtioRoot "$drv\$virtioOS\amd64"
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
            Add-WindowsCapability -Online -Name OpenSSH.Server~~~~0.0.1.0 -ErrorAction Stop | Out-Null
        } catch {
            # Fall back to the official Win32-OpenSSH x64 MSI when Windows
            # Update FoD is unavailable on Windows 10 22H2.
            $ProgressPreference = 'SilentlyContinue'
            Invoke-WebRequest 'https://github.com/PowerShell/Win32-OpenSSH/releases/download/10.4.0.0p1-Preview/OpenSSH-Win64-v10.4.0.0.msi' -OutFile C:\openssh-install.msi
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
            -PropertyType String -Force | Out-Null
    }},
    @{ Name = 'Open firewall for SSH'; Action = {
        if (Get-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -ErrorAction SilentlyContinue) {
            Set-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -Profile Any -Enabled True
        } else {
            New-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -DisplayName 'OpenSSH Server (sshd)' `
                -Enabled True -Profile Any -Direction Inbound -Protocol TCP -Action Allow -LocalPort 22 | Out-Null
        }
    }},
    @{ Name = 'Disable Windows Defender real-time scanning'; Action = {
        try {
            Set-MpPreference -DisableRealtimeMonitoring $true
        } catch {
            $serial.WriteLine("WARN: Set-MpPreference failed: $($_.Exception.Message)")
        }
    }},
    @{ Name = 'Install Git for Windows (x64)'; Action = {
        $ProgressPreference = 'SilentlyContinue'
        Invoke-WebRequest 'https://github.com/git-for-windows/git/releases/download/v2.49.0.windows.1/Git-2.49.0-64-bit.exe' -OutFile C:\git-install.exe
        Start-Process C:\git-install.exe -ArgumentList '/VERYSILENT','/NORESTART','/NOCANCEL','/SP-','/CLOSEAPPLICATIONS','/RESTARTAPPLICATIONS','/COMPONENTS=icons,ext\reg\shellhere,assoc,assoc_sh','/GitOnlyOnPath' -Wait
        Remove-Item C:\git-install.exe -ErrorAction SilentlyContinue
    }},
    @{ Name = 'Install PowerShell Core (x64)'; Action = {
        $ProgressPreference = 'SilentlyContinue'
        Invoke-WebRequest 'https://github.com/PowerShell/PowerShell/releases/download/v7.6.0/PowerShell-7.6.0-win-x64.msi' -OutFile C:\pwsh-install.msi
        Start-Process msiexec.exe -ArgumentList '/i','C:\pwsh-install.msi','/quiet','ADD_EXPLORER_CONTEXT_MENU_OPENPOWERSHELL=1','ADD_FILE_CONTEXT_MENU_RUNPOWERSHELL=1','ENABLE_PSREMOTING=0','REGISTER_MANIFEST=1','USE_MU=0','ENABLE_MU=0','ADD_PATH=1' -Wait
        Remove-Item C:\pwsh-install.msi -ErrorAction SilentlyContinue
    }},
    @{ Name = 'Set SSH shell to pwsh'; Action = {
        # Disable Intel CET UserShadowStack for pwsh.exe (.NET 10 /CETCOMPAT)
        # on unpatched Windows 10 22H2 RTM, which fails CoreCLR's CET startup
        # check (0x80131506) on CET-capable hosts such as Windows WHPX.
        if ($virtioOS -eq 'w10') {
            Set-ProcessMitigation -Name pwsh.exe -Disable UserShadowStack -ErrorAction SilentlyContinue
        }
        $pwsh = Join-Path $Env:ProgramFiles 'PowerShell\*\pwsh.exe' -Resolve -ErrorAction SilentlyContinue
        if ($pwsh) {
            New-ItemProperty -Path 'HKLM:\SOFTWARE\OpenSSH' -Name DefaultShell -Value $pwsh -PropertyType String -Force | Out-Null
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
        powercfg /change standby-timeout-ac 0
        powercfg /change standby-timeout-dc 0
        powercfg /change monitor-timeout-ac 0
        powercfg /change monitor-timeout-dc 0
        powercfg /change hibernate-timeout-ac 0
        powercfg /change hibernate-timeout-dc 0
        powercfg /hibernate off

        Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Services\Tcpip\Parameters' -Name 'InitialRetransmissionInterval' -Value 500 -Type DWord -Force
        Get-NetIPInterface -AddressFamily IPv4 -ErrorAction SilentlyContinue | Set-NetIPInterface -DadTransmits 0 -ErrorAction SilentlyContinue
        & bcdedit.exe /set '{default}' recoveryenabled no | Out-Null
        & bcdedit.exe /set '{default}' bootstatuspolicy IgnoreAllFailures | Out-Null
        & bcdedit.exe /timeout 0 | Out-Null
        & bcdedit.exe /ems '{default}' on | Out-Null
        & bcdedit.exe /emssettings EMSPORT:1 EMSBAUDRATE:115200 | Out-Null
        & bcdedit.exe /set '{bootmgr}' bootems yes | Out-Null

        Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\Terminal Server' -Name fDenyTSConnections -Value 0
        Enable-NetFirewallRule -DisplayGroup 'Remote Desktop' -ErrorAction SilentlyContinue

        # Clear cached display modes recorded during QEMU build boots so
        # BasicDisplay.sys adopts whatever UEFI GOP resolution the VMM offers.
        Remove-Item 'HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers\Configuration\*' -Recurse -Force -ErrorAction SilentlyContinue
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
