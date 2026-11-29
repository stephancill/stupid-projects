using System.Collections.Concurrent;
using System.Net;
using System.Net.Sockets;
using System.Reflection;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using System.Text.RegularExpressions;
using System.Threading.Channels;
using Microsoft.AspNetCore.Builder;
using Microsoft.AspNetCore.Hosting;
using Microsoft.AspNetCore.Http;
using Microsoft.Extensions.Logging;

namespace StupidProjects;

/// The web app, the same HTTP API as the macOS app's `WebServer.swift`: login, live state over server-sent
/// events, spawning and stopping `claude --bg --remote-control` sessions, new projects and Wake-on-LAN.
/// Pages served by other instances use it cross-origin with a bearer token.
public sealed partial class WebServer
{
    public const int Port = 7447;
    const string SessionCookieName = "stupid_projects_session";
    static readonly TimeSpan SessionCookieMaxAge = TimeSpan.FromDays(30);
    static readonly byte[] AppHtml = Resource("app.html");
    static readonly byte[] LoginHtml = Resource("login.html");

    readonly string password;
    readonly string sessionToken;
    readonly Passkeys passkeys = new();
    readonly ConcurrentDictionary<Guid, Channel<string>> eventStreams = new();
    readonly ConcurrentDictionary<string, (string? Url, DateTimeOffset CheckedAt)> remoteUrls = new();
    readonly SemaphoreSlim refreshGate = new(1, 1);
    string? lastState;
    WebApplication? app;

    /// When the web app was last used, and how many Claude sessions are running, for keeping the computer awake.
    public DateTimeOffset LastActivity { get; private set; } = DateTimeOffset.MinValue;
    public int ActiveSessionCount { get; private set; }
    public bool HasOpenStreams => !eventStreams.IsEmpty;

    public WebServer(string password)
    {
        this.password = password;
        sessionToken = Convert.ToHexString(HMACSHA256.HashData(Encoding.UTF8.GetBytes(password),
            Encoding.UTF8.GetBytes("stupid-projects-session"))).ToLowerInvariant();
    }

    static byte[] Resource(string name)
    {
        using var stream = Assembly.GetExecutingAssembly().GetManifestResourceStream(name)
            ?? throw new InvalidOperationException($"Missing resource {name}");
        using var memory = new MemoryStream();
        stream.CopyTo(memory);
        return memory.ToArray();
    }

    public async Task StartAsync()
    {
        var builder = WebApplication.CreateSlimBuilder();
        builder.Logging.ClearProviders();
        // All interfaces so the tailnet can reach it; requests from peers other than loopback and Tailscale
        // are refused below (the firewall rule only opens the port to Tailscale too).
        builder.WebHost.ConfigureKestrel(options => options.ListenAnyIP(Port));
        app = builder.Build();
        app.Run(Handle);
        await app.StartAsync();
        Log.Event($"web server listening port={Port}");

        _ = Task.Run(async () =>
        {
            var ticks = 0;
            using var timer = new PeriodicTimer(TimeSpan.FromSeconds(3));
            while (await timer.WaitForNextTickAsync())
            {
                if (eventStreams.IsEmpty) continue;
                LastActivity = DateTimeOffset.Now;
                _ = RefreshAsync();
                // A comment every 15 seconds lets pages notice a stream that silently died, for example when
                // this computer sleeps.
                if (++ticks % 5 == 0) Broadcast(": ping\n\n");
            }
        });
    }

    async Task Handle(HttpContext context)
    {
        var request = context.Request;
        var response = context.Response;
        response.Headers.CacheControl = "no-store";

        var remote = context.Connection.RemoteIpAddress;
        if (remote == null || !IsAllowedPeer(remote))
        {
            Log.Event($"web connection rejected remote={remote}");
            context.Abort();
            return;
        }
        // Reject other hosts (DNS rebinding), since the API spawns processes.
        var host = request.Headers.Host.ToString();
        if (!IsAllowedHost(host))
        {
            await Text(response, 403, "Forbidden host");
            return;
        }
        // Pages served by another instance call this one cross-origin. Only origins on hosts that pass the
        // same check as `Host` are allowed, and cross-origin requests must use a bearer token: the session
        // cookie only counts for same-origin requests. `tailscale serve` keeps `Host`, so the page's own origin
        // is `https://<Host>` through it and `http://<Host>` on the plain port.
        var origin = request.Headers.Origin.ToString();
        var isCrossOrigin = origin.Length > 0 && origin != $"http://{host}" && origin != $"https://{host}";
        if (isCrossOrigin)
        {
            if (!IsAllowedOrigin(origin))
            {
                await Text(response, 403, "Forbidden origin");
                return;
            }
            response.Headers.AccessControlAllowOrigin = origin;
            response.Headers.Vary = "Origin";
        }
        if (request.Method == "OPTIONS")
        {
            if (!isCrossOrigin)
            {
                await Text(response, 404, "Not found");
                return;
            }
            response.Headers.AccessControlAllowMethods = "GET, POST";
            response.Headers.AccessControlAllowHeaders = "Authorization, Content-Type";
            response.Headers.AccessControlMaxAge = "600";
            // Chromium's Private Network Access preflight.
            if (request.Headers["Access-Control-Request-Private-Network"] == "true")
            {
                response.Headers["Access-Control-Allow-Private-Network"] = "true";
            }
            response.StatusCode = 204;
            return;
        }
        // A JSON body forces a CORS preflight for cross-origin writes.
        if (request.Method != "GET" && request.ContentType?.StartsWith("application/json", StringComparison.Ordinal) != true)
        {
            await Text(response, 415, "Expected application/json");
            return;
        }

        var path = request.Path.Value ?? "/";
        switch (request.Method, path)
        {
            case ("POST", "/api/login"):
                await Login(context);
                return;
            case ("POST", "/api/logout"):
                SetSessionCookie(response, "", TimeSpan.Zero);
                await Json(response, 200, new JsonObject());
                return;
            case ("GET", "/api/auth"):
                await Json(response, 200, new JsonObject
                {
                    ["passkeys"] = passkeys.Any(),
                    ["httpsURL"] = await Task.Run(Tailscale.HttpsUrl),
                });
                return;
            case ("POST", "/api/passkeys/login/options"):
                {
                    if (PasskeyRpId(context) is not { } rpId)
                    {
                        await Text(response, 400, await Task.Run(PasskeysNeedHttps));
                        return;
                    }
                    await Json(response, 200, new JsonObject { ["challenge"] = passkeys.NewChallenge("webauthn.get", rpId), ["rpId"] = rpId });
                    return;
                }
            case ("POST", "/api/passkeys/login"):
                await PasskeyLogin(context);
                return;
        }
        if (!IsAuthenticated(request, isCrossOrigin))
        {
            if (request.Method == "GET" && path == "/")
            {
                await Html(response, LoginHtml);
            }
            else
            {
                await Text(response, 401, "Log in first");
            }
            return;
        }
        LastActivity = DateTimeOffset.Now;

        switch (request.Method, path)
        {
            case ("GET", "/"):
                await Html(response, AppHtml);
                break;
            case ("GET", "/api/state"):
                await Raw(response, 200, "application/json", await Task.Run(LoadState));
                break;
            case ("GET", "/events"):
                await EventStream(context);
                break;
            case ("POST", "/api/token"):
                // For the connect popup, which hands the token to a page on another instance. Same-origin
                // only: other pages already have the token they would ask for.
                if (isCrossOrigin)
                {
                    await Text(response, 403, "Same-origin only");
                    break;
                }
                await Json(response, 200, new JsonObject { ["token"] = sessionToken });
                break;
            case ("POST", "/api/passkeys/register/options"):
                {
                    if (isCrossOrigin || PasskeyRpId(context) is not { } rpId)
                    {
                        await Text(response, 400, await Task.Run(PasskeysNeedHttps));
                        break;
                    }
                    await Json(response, 200, new JsonObject
                    {
                        ["challenge"] = passkeys.NewChallenge("webauthn.create", rpId),
                        ["rpId"] = rpId,
                        ["userId"] = Base64Url.Encode(RandomNumberGenerator.GetBytes(16)),
                        ["userName"] = $"stupid projects ({rpId.Split('.')[0]})",
                        ["credentialIds"] = new JsonArray(passkeys.Load().Where(p => p.RpId == rpId).Select(p => (JsonNode)p.Id!).ToArray()),
                    });
                    break;
                }
            case ("POST", "/api/passkeys/register"):
                {
                    var body = await ReadJson(request);
                    if (isCrossOrigin || PasskeyRpId(context) is not { } rpId || body == null)
                    {
                        await Text(response, 400, await Task.Run(PasskeysNeedHttps));
                        break;
                    }
                    if (passkeys.Register(body, rpId) is { } error)
                    {
                        Log.Event($"web passkey registration failed error={error}");
                        await Text(response, 400, error);
                        break;
                    }
                    Log.Event($"web passkey registered rpId={rpId}");
                    await Json(response, 200, new JsonObject());
                    break;
                }
            case ("POST", "/api/sessions"):
                {
                    var body = await ReadJson(request);
                    if (body?["path"]?.GetValueKind() != JsonValueKind.String)
                    {
                        await Text(response, 400, "Expected {\"path\": string}");
                        break;
                    }
                    await SpawnSession(response, body["path"]!.GetValue<string>());
                    break;
                }
            case ("POST", "/api/projects"):
                {
                    var body = await ReadJson(request);
                    if (body?["name"]?.GetValueKind() != JsonValueKind.String)
                    {
                        await Text(response, 400, "Expected {\"name\": string}");
                        break;
                    }
                    var name = body["name"]!.GetValue<string>();
                    if (!Projects.IsValidProjectName(name))
                    {
                        await Text(response, 400, Projects.ProjectNameRule);
                        break;
                    }
                    await CreateProject(response, name);
                    break;
                }
            case ("POST", "/api/sessions/stop"):
                {
                    var body = await ReadJson(request);
                    var id = body?["id"]?.GetValueKind() == JsonValueKind.String ? body["id"]!.GetValue<string>() : "";
                    if (id.Length == 0 || !id.All(char.IsAsciiLetterOrDigit))
                    {
                        await Text(response, 400, "Expected {\"id\": string}");
                        break;
                    }
                    await StopSession(response, id);
                    break;
                }
            case ("POST", "/api/wake"):
                {
                    var body = await ReadJson(request);
                    var mac = body?["mac"]?.GetValueKind() == JsonValueKind.String ? WakeOnLan.ParseMac(body["mac"]!.GetValue<string>()) : null;
                    if (mac == null)
                    {
                        await Text(response, 400, "Expected {\"mac\": \"aa:bb:cc:dd:ee:ff\"}");
                        break;
                    }
                    try
                    {
                        var targets = WakeOnLan.Send(mac);
                        Log.Event($"web wake mac={Convert.ToHexString(mac)} targets={string.Join(",", targets)}");
                        await Json(response, 200, new JsonObject { ["sentTo"] = new JsonArray(targets.Select(t => (JsonNode)t!).ToArray()) });
                    }
                    catch (Exception error)
                    {
                        await Text(response, 500, $"Wake-on-LAN failed: {error.Message}");
                    }
                    break;
                }
            default:
                await Text(response, 404, "Not found");
                break;
        }
    }

    bool IsAuthenticated(HttpRequest request, bool isCrossOrigin)
    {
        var authorization = request.Headers.Authorization.ToString();
        if (authorization.Length > 0)
        {
            return authorization.StartsWith("Bearer ", StringComparison.Ordinal)
                && ConstantTimeEquals(authorization["Bearer ".Length..], sessionToken);
        }
        if (isCrossOrigin) return false;
        return request.Cookies.TryGetValue(SessionCookieName, out var cookie) && ConstantTimeEquals(cookie, sessionToken);
    }

    /// Failed attempts are answered after a second to slow down guessing.
    async Task Login(HttpContext context)
    {
        var body = await ReadJson(context.Request);
        if (body?["password"]?.GetValueKind() != JsonValueKind.String)
        {
            await Text(context.Response, 400, "Expected {\"password\": string}");
            return;
        }
        // Passwords are off once a passkey exists. Deleting passkeys.json turns them back on.
        if (passkeys.Any())
        {
            await Text(context.Response, 403, "Passwords are off because a passkey is registered. Sign in with a passkey.");
            return;
        }
        if (!ConstantTimeEquals(body["password"]!.GetValue<string>(), password))
        {
            Log.Event($"web login failed remote={context.Connection.RemoteIpAddress}");
            await Task.Delay(TimeSpan.FromSeconds(1));
            await Text(context.Response, 401, "Wrong password");
            return;
        }
        Log.Event($"web login succeeded remote={context.Connection.RemoteIpAddress}");
        SetSessionCookie(context.Response, sessionToken, SessionCookieMaxAge);
        // Also returned for pages on other instances, which send it as a bearer token.
        await Json(context.Response, 200, new JsonObject { ["token"] = sessionToken });
    }

    async Task PasskeyLogin(HttpContext context)
    {
        var body = await ReadJson(context.Request);
        if (PasskeyRpId(context) is not { } rpId || body == null)
        {
            await Text(context.Response, 400, await Task.Run(PasskeysNeedHttps));
            return;
        }
        if (passkeys.Verify(body, rpId) is { } error)
        {
            Log.Event($"web passkey login failed error={error}");
            await Task.Delay(TimeSpan.FromSeconds(1));
            await Text(context.Response, 401, error);
            return;
        }
        Log.Event($"web passkey login succeeded rpId={rpId}");
        SetSessionCookie(context.Response, sessionToken, SessionCookieMaxAge);
        await Json(context.Response, 200, new JsonObject { ["token"] = sessionToken });
    }

    /// The WebAuthn RP ID when the request came through `tailscale serve` over HTTPS (a loopback peer with
    /// `X-Forwarded-Proto: https`): the `Host` name, which must be a MagicDNS name. Browsers only allow
    /// WebAuthn on HTTPS with a domain RP ID.
    static string? PasskeyRpId(HttpContext context)
    {
        var remote = context.Connection.RemoteIpAddress;
        if (remote == null || !IPAddress.IsLoopback(remote.IsIPv4MappedToIPv6 ? remote.MapToIPv4() : remote)) return null;
        if (context.Request.Headers["X-Forwarded-Proto"] != "https") return null;
        var name = context.Request.Headers.Host.ToString().Split(':', 2)[0].ToLowerInvariant();
        return name.EndsWith(".ts.net", StringComparison.Ordinal) ? name : null;
    }

    static string PasskeysNeedHttps() => Tailscale.HttpsUrl() is { } url
        ? $"Passkeys only work on {url}"
        : $"Passkeys need HTTPS. Run: tailscale serve --bg --https=443 http://127.0.0.1:{Port}";

    /// No `Secure` flag: the app is also served over plain HTTP, which Tailscale's WireGuard tunnel encrypts.
    static void SetSessionCookie(HttpResponse response, string value, TimeSpan maxAge) =>
        response.Headers.Append("Set-Cookie", $"{SessionCookieName}={value}; Path=/; Max-Age={(int)maxAge.TotalSeconds}; HttpOnly; SameSite=Strict");

    [GeneratedRegex("backgrounded · ([0-9a-f]+)")]
    private static partial Regex BackgroundedPattern();

    /// Spawns `claude --bg --remote-control <name>` in a known project, or in a folder directly inside
    /// `Projects.NewProjectsRoot`. The session runs under Claude Code's own background service, so it
    /// outlives this app.
    async Task SpawnSession(HttpResponse response, string path, string failurePrefix = "")
    {
        var (status, result) = await Task.Run(() =>
        {
            string name;
            var project = Projects.LoadAll(null).FirstOrDefault(p => string.Equals(p.Path, path, StringComparison.OrdinalIgnoreCase));
            if (project != null)
            {
                name = project.DisplayName;
                path = project.Path;
            }
            else if (Projects.IsNewProjectFolder(path))
            {
                name = Path.GetFileName(path.TrimEnd('\\'));
            }
            else
            {
                return (404, (JsonNode)$"Unknown project {path}");
            }
            var command = Claude.Run(["--bg", "--remote-control", name, "--name", name], path);
            Log.Event($"web spawn path={path} status={command.Status} output={command.Output} error={command.ErrorOutput}");
            var match = BackgroundedPattern().Match(command.Output);
            if (command.Status != 0 || !match.Success)
            {
                return (500, (JsonNode)(failurePrefix + command.Failure("claude --bg")));
            }
            return (200, new JsonObject { ["id"] = match.Groups[1].Value, ["path"] = path });
        });
        if (status == 200)
        {
            await Json(response, 200, result);
            _ = RefreshAsync();
        }
        else
        {
            await Text(response, status, result.GetValue<string>());
        }
    }

    /// Creates `<NewProjectsRoot>\<name>` and spawns a session in it. An existing folder is an error, not
    /// reused. If the spawn fails the folder is kept, and the error says so.
    async Task CreateProject(HttpResponse response, string name)
    {
        var directory = Path.Combine(Projects.NewProjectsRoot, name);
        if (Directory.Exists(directory) || File.Exists(directory))
        {
            await Text(response, 409, $"{directory} already exists");
            return;
        }
        try
        {
            if (!Directory.Exists(Projects.NewProjectsRoot)) throw new DirectoryNotFoundException($"{Projects.NewProjectsRoot} does not exist");
            Directory.CreateDirectory(directory);
        }
        catch (Exception error)
        {
            await Text(response, 500, $"Failed to create {directory}: {error.Message}");
            return;
        }
        Log.Event($"web created project path={directory}");
        await SpawnSession(response, directory, $"Created {directory}, but ");
    }

    async Task StopSession(HttpResponse response, string id)
    {
        var result = await Task.Run(() => Claude.Run(["stop", id]));
        Log.Event($"web stop id={id} status={result.Status} output={result.Output} error={result.ErrorOutput}");
        if (result.Status != 0)
        {
            await Text(response, 500, result.Failure("claude stop"));
            return;
        }
        await Json(response, 200, new JsonObject { ["id"] = id });
        _ = RefreshAsync();
    }

    async Task EventStream(HttpContext context)
    {
        var response = context.Response;
        response.ContentType = "text/event-stream";
        var channel = Channel.CreateUnbounded<string>();
        var key = Guid.NewGuid();
        eventStreams[key] = channel;
        try
        {
            await response.Body.FlushAsync(context.RequestAborted);
            if (lastState != null) channel.Writer.TryWrite($"data: {lastState}\n\n");
            _ = RefreshAsync();
            await foreach (var message in channel.Reader.ReadAllAsync(context.RequestAborted))
            {
                await response.WriteAsync(message, context.RequestAborted);
                await response.Body.FlushAsync(context.RequestAborted);
            }
        }
        catch (OperationCanceledException)
        {
        }
        catch (IOException)
        {
        }
        finally
        {
            eventStreams.TryRemove(key, out _);
        }
    }

    void Broadcast(string message)
    {
        foreach (var channel in eventStreams.Values) channel.Writer.TryWrite(message);
    }

    /// Loads the state and pushes it to event streams when it changed. Refreshes don't overlap.
    async Task RefreshAsync()
    {
        if (!await refreshGate.WaitAsync(0)) return;
        try
        {
            var state = await Task.Run(LoadState);
            if (state != lastState)
            {
                lastState = state;
                Broadcast($"data: {state}\n\n");
            }
        }
        finally
        {
            refreshGate.Release();
        }
    }

    string LoadState()
    {
        var projects = new JsonArray();
        foreach (var project in Projects.LoadAll(null))
        {
            var row = new JsonObject { ["path"] = project.Path, ["name"] = project.DisplayName };
            if (project.LastOpenedAt is { } lastOpenedAt) row["lastOpenedAt"] = lastOpenedAt.ToUnixTimeMilliseconds();
            projects.Add(row);
        }
        var state = new JsonObject
        {
            ["host"] = new JsonObject
            {
                ["name"] = Environment.MachineName,
                ["platform"] = "Windows",
                ["wakeMACs"] = new JsonArray(WakeOnLan.LocalMacs().Select(mac => (JsonNode)mac!).ToArray()),
            },
            ["projects"] = projects,
        };
        var result = Claude.Run(["agents", "--json"]);
        JsonArray? sessions = null;
        try
        {
            sessions = result.Status == 0 ? JsonNode.Parse(result.Output) as JsonArray : null;
        }
        catch (JsonException)
        {
        }
        if (sessions == null)
        {
            state["sessions"] = new JsonArray();
            state["error"] = result.Failure("claude agents --json");
            ActiveSessionCount = 0;
        }
        else
        {
            foreach (var session in sessions.OfType<JsonObject>())
            {
                if (session["kind"]?.ToString() == "background" && session["id"]?.ToString() is { } id)
                {
                    double? startedAt = session["startedAt"]?.GetValueKind() == JsonValueKind.Number ? session["startedAt"]!.GetValue<double>() : null;
                    session["remoteURL"] = RemoteUrl(id, startedAt);
                }
            }
            state["sessions"] = sessions;
            ActiveSessionCount = sessions.Count;
        }
        return state.ToJsonString();
    }

    [GeneratedRegex(@"https://claude\.ai/code/session_[A-Za-z0-9]+")]
    private static partial Regex RemoteUrlPattern();

    /// Found URLs are cached for good, since `claude logs` only keeps recent output. Misses are rechecked
    /// every refresh while a session is new and still connecting, then every 30 seconds.
    string? RemoteUrl(string id, double? startedAt)
    {
        remoteUrls.TryGetValue(id, out var cached);
        if (cached.Url != null) return cached.Url;
        var isNew = startedAt is { } started && DateTimeOffset.Now.ToUnixTimeMilliseconds() - started < 2 * 60 * 1000;
        if (cached.CheckedAt != default && !isNew && DateTimeOffset.Now - cached.CheckedAt < TimeSpan.FromSeconds(30)) return null;
        var result = Claude.Run(["logs", id]);
        var url = RemoteUrlPattern().Matches(result.Output).LastOrDefault()?.Value;
        remoteUrls[id] = (url, DateTimeOffset.Now);
        return url;
    }

    static async Task<JsonNode?> ReadJson(HttpRequest request)
    {
        try
        {
            return await JsonNode.ParseAsync(request.Body);
        }
        catch (JsonException)
        {
            return null;
        }
    }

    static Task Text(HttpResponse response, int status, string text) =>
        Raw(response, status, "text/plain; charset=utf-8", text);

    static Task Json(HttpResponse response, int status, JsonNode json) =>
        Raw(response, status, "application/json", json.ToJsonString());

    static Task Raw(HttpResponse response, int status, string contentType, string body)
    {
        response.StatusCode = status;
        response.ContentType = contentType;
        return response.WriteAsync(body);
    }

    static Task Html(HttpResponse response, byte[] html)
    {
        response.StatusCode = 200;
        response.ContentType = "text/html; charset=utf-8";
        return response.Body.WriteAsync(html).AsTask();
    }

    /// Loopback, Tailscale's IPv4 range (100.64.0.0/10) and its IPv6 prefix (fd7a:115c:a1e0::/48).
    static bool IsAllowedPeer(IPAddress address)
    {
        if (address.IsIPv4MappedToIPv6) address = address.MapToIPv4();
        if (IPAddress.IsLoopback(address)) return true;
        var bytes = address.GetAddressBytes();
        return address.AddressFamily == AddressFamily.InterNetwork
            ? bytes[0] == 100 && (bytes[1] & 0xC0) == 64
            : bytes.Take(6).SequenceEqual(new byte[] { 0xFD, 0x7A, 0x11, 0x5C, 0xA1, 0xE0 });
    }

    /// Guards against DNS rebinding: IP literals, `localhost`, Tailscale MagicDNS names (`*.ts.net`) and
    /// single-label MagicDNS short names cannot be a name an attacker controls.
    static bool IsAllowedHost(string hostHeader)
    {
        if (hostHeader.StartsWith('['))
        {
            var end = hostHeader.IndexOf(']');
            return end > 0 && IPAddress.TryParse(hostHeader[1..end], out var ipv6) && ipv6.AddressFamily == AddressFamily.InterNetworkV6;
        }
        return IsAllowedHostName(hostHeader.Split(':', 2)[0]);
    }

    static bool IsAllowedHostName(string host)
    {
        var name = host.ToLowerInvariant();
        if (name.Length == 0) return false;
        if (IPAddress.TryParse(name, out _)) return name.Contains(':') || name.Count(c => c == '.') == 3;
        return name == "localhost" || name.EndsWith(".ts.net", StringComparison.Ordinal) || !name.Contains('.');
    }

    /// An `Origin` of a page served by another instance: http(s) on a host that `IsAllowedHost` accepts.
    static bool IsAllowedOrigin(string origin) =>
        Uri.TryCreate(origin, UriKind.Absolute, out var uri)
        && uri.Scheme is "http" or "https"
        && uri.AbsolutePath == "/"
        && IsAllowedHostName(uri.Host.Trim('[', ']'));

    static bool ConstantTimeEquals(string a, string b) =>
        CryptographicOperations.FixedTimeEquals(Encoding.UTF8.GetBytes(a), Encoding.UTF8.GetBytes(b));
}
