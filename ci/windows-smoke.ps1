$ErrorActionPreference = 'Stop'

Add-Type @'
using System;
using System.Runtime.InteropServices;
using System.Text;
public static class NativeWindow {
    [DllImport("user32.dll")] public static extern IntPtr GetDlgItem(IntPtr window, int id);
    [DllImport("user32.dll")] public static extern IntPtr GetDesktopWindow();
    [DllImport("user32.dll")] public static extern IntPtr GetWindow(IntPtr window, uint command);
    [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr window, out uint pid);
    [DllImport("user32.dll")] public static extern bool PostMessageW(IntPtr window, uint message, IntPtr wparam, IntPtr lparam);
    [DllImport("user32.dll", CharSet=CharSet.Unicode)]
    public static extern IntPtr SendMessageW(IntPtr window, uint message, IntPtr wparam, StringBuilder lparam);
    [DllImport("user32.dll", CharSet=CharSet.Unicode)]
    public static extern IntPtr SendMessageW(IntPtr window, uint message, IntPtr wparam, string lparam);
    public static IntPtr FindMainWindow(int expectedPid) {
        const uint GW_CHILD = 5, GW_HWNDNEXT = 2;
        for (IntPtr window = GetWindow(GetDesktopWindow(), GW_CHILD);
             window != IntPtr.Zero; window = GetWindow(window, GW_HWNDNEXT)) {
            uint pid;
            GetWindowThreadProcessId(window, out pid);
            if (pid == expectedPid && GetDlgItem(window, 106) != IntPtr.Zero) return window;
        }
        return IntPtr.Zero;
    }
}
'@

function Wait-Until($description, [scriptblock]$condition) {
    $deadline = (Get-Date).AddSeconds(25)
    do {
        $exe.Refresh()
        if ($exe.HasExited) { throw "Desktop process exited with code $($exe.ExitCode) while waiting for $description" }
        if (& $condition) { return }
        Start-Sleep -Milliseconds 150
    } while ((Get-Date) -lt $deadline)
    throw "Timed out waiting for $description"
}

function Read-Control([IntPtr]$control) {
    $buffer = [Text.StringBuilder]::new(2048)
    [void][NativeWindow]::SendMessageW($control, 0x000D, [IntPtr]$buffer.Capacity, $buffer)
    return $buffer.ToString()
}

# Launch from a directory containing only the application. The executable fixture
# provides the Docker CLI responses without installing or starting Docker Desktop on the runner.
$isolated = Join-Path $env:RUNNER_TEMP 'docker-manager-smoke'
New-Item -ItemType Directory -Path $isolated -Force | Out-Null
Copy-Item dist/DockerManager-windows-amd64.exe $isolated
$env:PATH = "$(Resolve-Path .ci-bin);$env:SystemRoot\System32;$env:SystemRoot"
$exe = Start-Process -FilePath (Join-Path $isolated 'DockerManager-windows-amd64.exe') -WorkingDirectory $isolated -PassThru
try {
    Wait-Until 'the native window' { [NativeWindow]::FindMainWindow($exe.Id) -ne [IntPtr]::Zero }
    $window = [NativeWindow]::FindMainWindow($exe.Id)
    $list = [NativeWindow]::GetDlgItem($window, 106)
    $output = [NativeWindow]::GetDlgItem($window, 114)

    Wait-Until 'the Docker fixture to appear' {
        [NativeWindow]::SendMessageW($list, 0x018B, [IntPtr]::Zero, [string]::Empty).ToInt64() -eq 1
    }
    # LBN_SELCHANGE for the single fixture row.
    [void][NativeWindow]::SendMessageW($list, 0x0186, [IntPtr]::Zero, [string]::Empty)
    [void][NativeWindow]::PostMessageW($window, 0x0111, [IntPtr](0x10000 + 106), $list)
    Wait-Until 'container logs' { (Read-Control $output).Contains('windows-smoke-log') }

    [void][NativeWindow]::PostMessageW($window, 0x0111, [IntPtr]113, [IntPtr]::Zero)
    $command = [NativeWindow]::GetDlgItem($window, 115)
    Wait-Until 'console activation' { (Read-Control $output).Length -gt 0 -and -not (Read-Control $output).Contains('windows-smoke-log') }
    [void][NativeWindow]::SendMessageW($command, 0x000C, [IntPtr]::Zero, 'echo smoke')
    [void][NativeWindow]::PostMessageW($window, 0x0111, [IntPtr]116, [IntPtr]::Zero)
    Wait-Until 'command output' { (Read-Control $output).Contains('windows-smoke-exec') }

    [void][NativeWindow]::PostMessageW($window, 0x0010, [IntPtr]::Zero, [IntPtr]::Zero)
    if (-not $exe.WaitForExit(5000) -or $exe.ExitCode -ne 0) { throw 'Application did not close cleanly' }
    Write-Host 'Standalone Windows executable opened, listed a container, streamed logs, ran a command and closed.'
} finally {
    if (-not $exe.HasExited) { Stop-Process -Id $exe.Id -Force }
}
