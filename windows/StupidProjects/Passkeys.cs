using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;

namespace StupidProjects;

/// WebAuthn passkeys without CBOR: at registration the browser sends the public key as SPKI DER
/// (`getPublicKey()`), and at login the authenticator data, client data and an ES256 signature. Passkeys are
/// stored in `passkeys.json` next to `web-password`, which is read on every use, so deleting the file turns
/// passwords back on without a restart.
public sealed class Passkeys
{
    public sealed record Passkey(string Id, string PublicKey, string RpId, long CreatedAt);
    sealed record Challenge(string Type, string RpId, DateTimeOffset Expires);

    static readonly TimeSpan ChallengeLifetime = TimeSpan.FromMinutes(2);
    // Same field names as the macOS app's file.
    static readonly JsonSerializerOptions FileFormat = new() { PropertyNamingPolicy = JsonNamingPolicy.CamelCase, WriteIndented = true };
    readonly object gate = new();
    readonly Dictionary<string, Challenge> challenges = new();

    /// An unreadable file counts as having passkeys, so passwords stay off.
    public bool Any()
    {
        try
        {
            return Load().Count > 0;
        }
        catch (Exception error) when (error is JsonException or IOException or UnauthorizedAccessException)
        {
            return true;
        }
    }

    public List<Passkey> Load()
    {
        lock (gate)
        {
            try
            {
                return JsonSerializer.Deserialize<List<Passkey>>(File.ReadAllText(Paths.PasskeysFile), FileFormat) ?? [];
            }
            catch (FileNotFoundException)
            {
                return [];
            }
            catch (DirectoryNotFoundException)
            {
                return [];
            }
        }
    }

    /// A single-use challenge for `webauthn.create` or `webauthn.get` on `rpId`, valid for 2 minutes.
    public string NewChallenge(string type, string rpId)
    {
        var challenge = Base64Url.Encode(RandomNumberGenerator.GetBytes(32));
        lock (gate)
        {
            var now = DateTimeOffset.Now;
            foreach (var expired in challenges.Where(pair => pair.Value.Expires < now).Select(pair => pair.Key).ToList())
            {
                challenges.Remove(expired);
            }
            challenges[challenge] = new Challenge(type, rpId, now + ChallengeLifetime);
        }
        return challenge;
    }

    /// Checks a `navigator.credentials.create` result and stores the passkey. Returns an error message, or null.
    public string? Register(JsonNode body, string rpId)
    {
        var id = body["id"]?.GetValueKind() == JsonValueKind.String ? body["id"]!.GetValue<string>() : "";
        var clientData = Bytes(body, "clientDataJSON");
        var authenticatorData = Bytes(body, "authenticatorData");
        var publicKey = Bytes(body, "publicKey");
        var algorithm = body["publicKeyAlgorithm"]?.GetValueKind() == JsonValueKind.Number ? body["publicKeyAlgorithm"]!.GetValue<int>() : 0;
        if (id.Length == 0 || id.Length > 1024 || clientData == null || authenticatorData == null || publicKey == null)
        {
            return "Expected {id, clientDataJSON, authenticatorData, publicKey, publicKeyAlgorithm}";
        }
        if (algorithm != -7) return "Only ES256 passkeys are supported";
        if (CheckClientData(clientData, "webauthn.create", rpId) is { } clientError) return clientError;
        if (CheckAuthenticatorData(authenticatorData, rpId) is { } authError) return authError;
        try
        {
            using var key = ECDsa.Create();
            key.ImportSubjectPublicKeyInfo(publicKey, out _);
            if (key.ExportParameters(false).Curve.Oid.Value != ECCurve.NamedCurves.nistP256.Oid.Value) return "Expected a P-256 key";
        }
        catch (CryptographicException)
        {
            return "Invalid public key";
        }
        lock (gate)
        {
            var passkeys = Load();
            if (passkeys.Any(passkey => passkey.Id == id)) return "That passkey is already registered";
            passkeys.Add(new Passkey(id, Base64Url.Encode(publicKey), rpId, DateTimeOffset.Now.ToUnixTimeMilliseconds()));
            Directory.CreateDirectory(Paths.DataDirectory);
            File.WriteAllText(Paths.PasskeysFile, JsonSerializer.Serialize(passkeys, FileFormat));
        }
        return null;
    }

    /// Checks a `navigator.credentials.get` result against the stored passkeys. Returns an error message, or null.
    public string? Verify(JsonNode body, string rpId)
    {
        var id = body["id"]?.GetValueKind() == JsonValueKind.String ? body["id"]!.GetValue<string>() : "";
        var clientData = Bytes(body, "clientDataJSON");
        var authenticatorData = Bytes(body, "authenticatorData");
        var signature = Bytes(body, "signature");
        if (id.Length == 0 || clientData == null || authenticatorData == null || signature == null)
        {
            return "Expected {id, clientDataJSON, authenticatorData, signature}";
        }
        var passkey = Load().FirstOrDefault(candidate => candidate.Id == id && candidate.RpId == rpId);
        if (passkey == null) return "Unknown passkey";
        if (CheckClientData(clientData, "webauthn.get", rpId) is { } clientError) return clientError;
        if (CheckAuthenticatorData(authenticatorData, rpId) is { } authError) return authError;
        try
        {
            using var key = ECDsa.Create();
            key.ImportSubjectPublicKeyInfo(Base64Url.Decode(passkey.PublicKey), out _);
            var signed = authenticatorData.Concat(SHA256.HashData(clientData)).ToArray();
            return key.VerifyData(signed, signature, HashAlgorithmName.SHA256, DSASignatureFormat.Rfc3279DerSequence)
                ? null
                : "Invalid signature";
        }
        catch (CryptographicException)
        {
            return "Invalid signature";
        }
    }

    /// The type, a challenge this server issued for that type and RP ID (used up here), and the origin.
    string? CheckClientData(byte[] clientDataJSON, string type, string rpId)
    {
        JsonNode? clientData;
        try
        {
            clientData = JsonNode.Parse(clientDataJSON);
        }
        catch (JsonException)
        {
            return "Invalid clientDataJSON";
        }
        if (clientData?["type"]?.ToString() != type) return "Wrong clientData type";
        var challenge = clientData["challenge"]?.ToString() ?? "";
        Challenge? issued;
        lock (gate)
        {
            if (challenges.Remove(challenge, out issued) && issued.Expires < DateTimeOffset.Now) issued = null;
        }
        if (issued == null || issued.Type != type || issued.RpId != rpId) return "Unknown or expired challenge, try again";
        if (clientData["origin"]?.ToString() != $"https://{rpId}") return "Wrong origin";
        return null;
    }

    /// `rpIdHash` (the first 32 bytes) must be SHA-256 of the RP ID, and the user-present flag must be set.
    static string? CheckAuthenticatorData(byte[] authenticatorData, string rpId)
    {
        if (authenticatorData.Length < 37) return "Invalid authenticatorData";
        if (!authenticatorData.AsSpan(0, 32).SequenceEqual(SHA256.HashData(Encoding.UTF8.GetBytes(rpId)))) return "Wrong RP ID";
        if ((authenticatorData[32] & 0x01) == 0) return "User not present";
        return null;
    }

    static byte[]? Bytes(JsonNode body, string name)
    {
        if (body[name]?.GetValueKind() != JsonValueKind.String) return null;
        try
        {
            return Base64Url.Decode(body[name]!.GetValue<string>());
        }
        catch (FormatException)
        {
            return null;
        }
    }
}

public static class Base64Url
{
    public static string Encode(byte[] bytes) => Convert.ToBase64String(bytes).TrimEnd('=').Replace('+', '-').Replace('/', '_');

    public static byte[] Decode(string text)
    {
        var base64 = text.Replace('-', '+').Replace('_', '/');
        return Convert.FromBase64String(base64.PadRight(base64.Length + (4 - base64.Length % 4) % 4, '='));
    }
}

/// The HTTPS address `tailscale serve` gives this app, from `tailscale serve status --json`: the web handler
/// on port 443 that proxies `/` to the app's port.
public static class Tailscale
{
    static readonly object Gate = new();
    static string? cachedUrl;
    static DateTimeOffset checkedAt;

    public static string? HttpsUrl()
    {
        lock (Gate) return LoadHttpsUrl();
    }

    static string? LoadHttpsUrl()
    {
        // Rechecked at most once a minute, so `tailscale serve` set up later is picked up.
        if (cachedUrl != null || DateTimeOffset.Now - checkedAt < TimeSpan.FromMinutes(1)) return cachedUrl;
        checkedAt = DateTimeOffset.Now;
        var executable = ExecutablePath();
        if (executable == null) return null;
        var result = Process.Run(executable, ["serve", "status", "--json"]);
        if (result.Status != 0) return null;
        try
        {
            var web = JsonNode.Parse(result.Output)?["Web"]?.AsObject();
            foreach (var (hostPort, handlers) in web ?? [])
            {
                var proxy = handlers?["Handlers"]?["/"]?["Proxy"]?.ToString();
                if (hostPort.EndsWith(":443", StringComparison.Ordinal) && proxy?.TrimEnd('/') is { } target
                    && (target == $"http://127.0.0.1:{WebServer.Port}" || target == $"http://localhost:{WebServer.Port}"))
                {
                    cachedUrl = $"https://{hostPort[..^4]}";
                    Log.Event($"tailscale serve url={cachedUrl}");
                }
            }
        }
        catch (Exception error) when (error is JsonException or InvalidOperationException)
        {
        }
        return cachedUrl;
    }

    static string? ExecutablePath()
    {
        var path = Environment.GetEnvironmentVariable("PATH") ?? "";
        foreach (var directory in path.Split(Path.PathSeparator, StringSplitOptions.RemoveEmptyEntries))
        {
            var candidate = Path.Combine(directory.Trim('"'), "tailscale.exe");
            if (File.Exists(candidate)) return candidate;
        }
        var installed = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.ProgramFiles), "Tailscale", "tailscale.exe");
        return File.Exists(installed) ? installed : null;
    }
}
