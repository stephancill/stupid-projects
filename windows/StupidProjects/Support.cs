using System.Diagnostics;
using System.Net;
using System.Net.NetworkInformation;
using System.Net.Sockets;
using System.Runtime.InteropServices;
using System.Text;
using System.Text.Json;

namespace StupidProjects;

public static class Paths
{
    public static readonly string DataDirectory = Path.Combine(
        Environment.GetFolderPath(Environment.SpecialFolder.ApplicationData), "StupidProjects");
    public static readonly string PasswordFile = Path.Combine(DataDirectory, "web-password");
    public static readonly string PasskeysFile = Path.Combine(DataDirectory, "passkeys.json");
    public static readonly string SettingsFile = Path.Combine(DataDirectory, "settings.json");
    public static readonly string LogFile = Path.Combine(DataDirectory, "StupidProjects.log");
}

public static class Log
{
    static readonly object Gate = new();

    public static void Event(string message)
    {
        lock (Gate)
        {
            try
            {
                Directory.CreateDirectory(Paths.DataDirectory);
                File.AppendAllText(Paths.LogFile, $"{DateTimeOffset.Now:O} {message}{Environment.NewLine}");
            }
            catch (IOException)
            {
            }
        }
    }
}

/// The tray menu's `Run claude on Open` setting, in `%APPDATA%\StupidProjects\settings.json`.
public static class Settings
{
    sealed record Values(bool RunClaudeOnOpen);

    public static bool RunClaudeOnOpen
    {
        get
        {
            try
            {
                return JsonSerializer.Deserialize<Values>(File.ReadAllText(Paths.SettingsFile))?.RunClaudeOnOpen ?? false;
            }
            catch (Exception error) when (error is IOException or JsonException)
            {
                return false;
            }
        }
        set
        {
            Directory.CreateDirectory(Paths.DataDirectory);
            File.WriteAllText(Paths.SettingsFile, JsonSerializer.Serialize(new Values(value)));
        }
    }
}

public sealed record CommandResult(string Output, string ErrorOutput, int Status)
{
    /// Some failures, such as "Workspace not trusted", are printed to stdout.
    public string Failure(string command)
    {
        var detail = ErrorOutput.Trim();
        if (detail.Length == 0) detail = Output.Trim();
        return $"{command} failed (exit {Status}){(detail.Length == 0 ? "" : $": {detail}")}";
    }
}

public static class Claude
{
    /// The native `claude.exe`: first on PATH, then the npm global install that `claude.cmd` wraps.
    /// Running it directly avoids `cmd.exe` quoting.
    public static string ExecutablePath()
    {
        var path = Environment.GetEnvironmentVariable("PATH") ?? "";
        foreach (var directory in path.Split(Path.PathSeparator, StringSplitOptions.RemoveEmptyEntries))
        {
            var candidate = Path.Combine(directory.Trim('"'), "claude.exe");
            if (File.Exists(candidate)) return candidate;
        }
        var npm = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.ApplicationData),
            "npm", "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe");
        if (File.Exists(npm)) return npm;
        var native = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.UserProfile), ".local", "bin", "claude.exe");
        if (File.Exists(native)) return native;
        throw new FileNotFoundException("claude.exe was not found on PATH or in the npm global folder");
    }

    public static CommandResult Run(IEnumerable<string> arguments, string? directory = null)
    {
        string executable;
        try
        {
            executable = ExecutablePath();
        }
        catch (FileNotFoundException error)
        {
            return new CommandResult("", error.Message, -1);
        }
        return Process.Run(executable, arguments, directory);
    }
}

public static class Process
{
    public static CommandResult Run(string executable, IEnumerable<string> arguments, string? directory = null)
    {
        var info = new ProcessStartInfo(executable)
        {
            UseShellExecute = false,
            CreateNoWindow = true,
            RedirectStandardInput = true,
            RedirectStandardOutput = true,
            RedirectStandardError = true,
            StandardOutputEncoding = Encoding.UTF8,
            StandardErrorEncoding = Encoding.UTF8,
        };
        foreach (var argument in arguments) info.ArgumentList.Add(argument);
        if (directory != null) info.WorkingDirectory = directory;
        try
        {
            using var process = System.Diagnostics.Process.Start(info)!;
            process.StandardInput.Close();
            var error = process.StandardError.ReadToEndAsync();
            var output = process.StandardOutput.ReadToEnd();
            process.WaitForExit();
            return new CommandResult(output, error.Result, process.ExitCode);
        }
        catch (Exception error) when (error is System.ComponentModel.Win32Exception or InvalidOperationException)
        {
            return new CommandResult("", error.Message, -1);
        }
    }
}

public static class WakeOnLan
{
    public static byte[]? ParseMac(string value)
    {
        var hex = new string(value.Where(Uri.IsHexDigit).ToArray());
        if (hex.Length != 12 || !value.All(c => Uri.IsHexDigit(c) || c == ':' || c == '-')) return null;
        return Convert.FromHexString(hex);
    }

    /// MAC addresses of up, physical Ethernet and Wi-Fi adapters, for other instances to wake this computer.
    public static List<string> LocalMacs() => NetworkInterface.GetAllNetworkInterfaces()
        .Where(adapter => adapter.OperationalStatus == OperationalStatus.Up
            && adapter.NetworkInterfaceType is NetworkInterfaceType.Ethernet or NetworkInterfaceType.Wireless80211
            && !adapter.Description.Contains("Virtual", StringComparison.OrdinalIgnoreCase)
            && !adapter.Description.Contains("Hyper-V", StringComparison.OrdinalIgnoreCase)
            && adapter.GetIPProperties().GatewayAddresses.Count > 0)
        .Select(adapter => string.Join(":", adapter.GetPhysicalAddress().GetAddressBytes().Select(b => b.ToString("x2"))))
        .Where(mac => mac.Length == 17)
        .ToList();

    /// Sends the magic packet to UDP 7 and 9 on the limited broadcast address and every up IPv4 interface's
    /// broadcast address.
    public static List<string> Send(byte[] mac)
    {
        var packet = Enumerable.Repeat((byte)0xFF, 6).Concat(Enumerable.Repeat(mac, 16).SelectMany(b => b)).ToArray();
        var targets = new List<IPAddress> { IPAddress.Broadcast };
        foreach (var adapter in NetworkInterface.GetAllNetworkInterfaces().Where(a => a.OperationalStatus == OperationalStatus.Up))
        {
            foreach (var unicast in adapter.GetIPProperties().UnicastAddresses)
            {
                if (unicast.Address.AddressFamily != AddressFamily.InterNetwork || IPAddress.IsLoopback(unicast.Address)) continue;
                var address = unicast.Address.GetAddressBytes();
                var mask = unicast.IPv4Mask.GetAddressBytes();
                var broadcast = new IPAddress(address.Select((b, i) => (byte)(b | ~mask[i])).ToArray());
                if (!targets.Contains(broadcast)) targets.Add(broadcast);
            }
        }
        using var client = new UdpClient { EnableBroadcast = true };
        var sent = new List<string>();
        Exception? lastError = null;
        foreach (var target in targets)
        {
            foreach (var port in new[] { 7, 9 })
            {
                try
                {
                    client.Send(packet, packet.Length, new IPEndPoint(target, port));
                    sent.Add($"{target}:{port}");
                }
                catch (SocketException error)
                {
                    lastError = error;
                }
            }
        }
        if (sent.Count == 0) throw lastError ?? new InvalidOperationException("No broadcast addresses");
        return sent;
    }
}

/// Keeps Windows from sleeping while it is in use remotely. After a Wake-on-LAN wake Windows goes back to
/// sleep within minutes unless something asks it not to.
public static partial class Power
{
    const uint SystemRequired = 0x00000001;

    [LibraryImport("kernel32.dll")]
    private static partial uint SetThreadExecutionState(uint flags);

    /// Resets the system idle timer once. Call it periodically while the computer should stay awake.
    public static void PokeSystemRequired() => SetThreadExecutionState(SystemRequired);
}
