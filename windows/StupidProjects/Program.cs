using System.Diagnostics;
using System.Security.Cryptography;

namespace StupidProjects;

static class Program
{
    [STAThread]
    static void Main()
    {
        // One instance per user, so a second launch (for example the logon task) does nothing.
        using var mutex = new Mutex(true, @"Local\net.stupidtech.StupidProjects", out var isFirst);
        if (!isFirst) return;

        ApplicationConfiguration.Initialize();
        Application.ThreadException += (_, args) => Log.Event($"ui exception {args.Exception}");
        AppDomain.CurrentDomain.UnhandledException += (_, args) => Log.Event($"unhandled exception {args.ExceptionObject}");
        Application.Run(new TrayContext());
    }
}

/// The tray icon and its menu, the Windows counterpart of the macOS menu bar item. Projects open in Windows
/// Terminal.
sealed class TrayContext : ApplicationContext
{
    const int MaxRecentProjects = 30;
    readonly NotifyIcon icon;
    readonly ContextMenuStrip menu = new();
    readonly System.Windows.Forms.Timer awakeTimer = new() { Interval = 30_000 };
    WebServer? server;
    string? password;

    public TrayContext()
    {
        using var iconStream = typeof(TrayContext).Assembly.GetManifestResourceStream("icon.ico")!;
        icon = new NotifyIcon
        {
            Icon = new Icon(iconStream, SystemInformation.SmallIconSize),
            Text = "stupid projects",
            ContextMenuStrip = menu,
            Visible = true,
        };
        menu.Opening += (_, _) => RebuildMenu();
        icon.MouseClick += (_, args) =>
        {
            if (args.Button == MouseButtons.Left) OpenWebApp();
        };
        RebuildMenu();
        StartWebServer();

        // Windows goes back to sleep minutes after a Wake-on-LAN wake unless asked not to. Stay awake while
        // Claude sessions run, a page is watching, or the web app was used in the last 10 minutes.
        awakeTimer.Tick += (_, _) =>
        {
            if (server == null) return;
            if (server.ActiveSessionCount > 0 || server.HasOpenStreams || DateTimeOffset.Now - server.LastActivity < TimeSpan.FromMinutes(10))
            {
                Power.PokeSystemRequired();
            }
        };
        awakeTimer.Start();
    }

    async void StartWebServer()
    {
        try
        {
            password = LoadOrCreatePassword();
        }
        catch (Exception error)
        {
            ShowError($"Failed to load the web app password at {Paths.PasswordFile}: {error.Message}");
            return;
        }
        try
        {
            var webServer = new WebServer(password);
            await webServer.StartAsync();
            server = webServer;
        }
        catch (Exception error)
        {
            Log.Event($"web server failed error={error}");
            ShowError($"Failed to start the web app on port {WebServer.Port}: {error.Message}");
        }
    }

    void RebuildMenu()
    {
        menu.Items.Clear();
        var projects = Projects.LoadAll(MaxRecentProjects);
        if (projects.Count == 0)
        {
            menu.Items.Add(new ToolStripMenuItem("No Projects") { Enabled = false });
        }
        foreach (var project in projects.Take(10)) menu.Items.Add(ProjectItem(project));
        if (projects.Count > 10)
        {
            var more = new ToolStripMenuItem("More");
            foreach (var project in projects.Skip(10)) more.DropDownItems.Add(ProjectItem(project));
            menu.Items.Add(more);
        }
        menu.Items.Add(new ToolStripSeparator());
        menu.Items.Add(new ToolStripMenuItem("Run claude on Open", null, (_, _) => Settings.RunClaudeOnOpen = !Settings.RunClaudeOnOpen)
        {
            Checked = Settings.RunClaudeOnOpen,
        });
        menu.Items.Add(new ToolStripMenuItem("Open Web App", null, (_, _) => OpenWebApp()));
        menu.Items.Add(new ToolStripMenuItem("Copy Web App Password", null, (_, _) =>
        {
            if (password != null) Clipboard.SetText(password);
        }) { Enabled = password != null });
        menu.Items.Add(new ToolStripSeparator());
        menu.Items.Add(new ToolStripMenuItem("Quit", null, (_, _) =>
        {
            icon.Visible = false;
            Application.Exit();
        }));
    }

    ToolStripMenuItem ProjectItem(Project project)
    {
        var age = project.LastOpenedAt is { } lastOpenedAt ? $"  {RelativeTime(lastOpenedAt)}" : "";
        return new ToolStripMenuItem(project.DisplayName.Replace("&", "&&") + age, null, (_, _) => OpenProject(project))
        {
            ToolTipText = project.Path,
        };
    }

    /// Opens a new Windows Terminal tab in the project, running `claude` when `Run claude on Open` is on.
    /// PowerShell resolves `claude` (an npm `.cmd`/`.ps1` shim) like a normal terminal would.
    static void OpenProject(Project project)
    {
        var info = new ProcessStartInfo("wt.exe") { UseShellExecute = false };
        foreach (var argument in new[] { "-w", "0", "new-tab", "--title", project.DisplayName, "-d", project.Path }) info.ArgumentList.Add(argument);
        if (Settings.RunClaudeOnOpen)
        {
            foreach (var argument in new[] { "powershell.exe", "-NoLogo", "-NoExit", "-Command", "claude" }) info.ArgumentList.Add(argument);
        }
        Log.Event($"menu selected path={project.Path}");
        try
        {
            System.Diagnostics.Process.Start(info);
        }
        catch (Exception error)
        {
            ShowError($"Failed to open Windows Terminal: {error.Message}");
        }
    }

    /// The `tailscale serve` HTTPS address when there is one, since passkeys only work there.
    static void OpenWebApp() =>
        System.Diagnostics.Process.Start(new ProcessStartInfo(Tailscale.HttpsUrl() ?? $"http://127.0.0.1:{WebServer.Port}") { UseShellExecute = true });

    static string RelativeTime(DateTimeOffset date)
    {
        var seconds = Math.Max(0, (int)(DateTimeOffset.Now - date).TotalSeconds);
        if (seconds < 60) return $"{seconds}s";
        if (seconds < 3600) return $"{seconds / 60}m";
        if (seconds < 86400) return $"{seconds / 3600}h";
        var days = seconds / 86400;
        return days < 7 ? $"{days}d" : $"{days / 7}w";
    }

    static void ShowError(string message)
    {
        Log.Event($"error {message}");
        MessageBox.Show(message, "stupid projects", MessageBoxButtons.OK, MessageBoxIcon.Error);
    }

    /// Reads the web app password, creating a random one on first launch: 4 groups of 5 characters from a
    /// 32-letter alphabet without i, l, o and 1 (100 bits), like the macOS app.
    static string LoadOrCreatePassword()
    {
        if (File.Exists(Paths.PasswordFile))
        {
            var existing = File.ReadAllText(Paths.PasswordFile).Trim();
            if (existing.Length == 0) throw new InvalidDataException("The password file is empty");
            return existing;
        }
        const string alphabet = "abcdefghjkmnpqrstuvwxyz023456789";
        var bytes = RandomNumberGenerator.GetBytes(20);
        var characters = bytes.Select(b => alphabet[b % alphabet.Length]).ToArray();
        var password = string.Join("-", Enumerable.Range(0, 4).Select(i => new string(characters, i * 5, 5)));
        Directory.CreateDirectory(Paths.DataDirectory);
        File.WriteAllText(Paths.PasswordFile, password + Environment.NewLine);
        Log.Event($"web password created path={Paths.PasswordFile}");
        return password;
    }
}
