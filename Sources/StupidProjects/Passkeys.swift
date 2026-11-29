import CryptoKit
import Foundation

let webPasskeysURL = webPasswordURL.deletingLastPathComponent().appendingPathComponent("passkeys.json")

struct StoredPasskey: Codable {
    let id: String
    /// SPKI DER, base64url.
    let publicKey: String
    let rpId: String
    let createdAt: Int64
}

/// WebAuthn passkeys without CBOR: at registration the browser sends the public key as SPKI DER
/// (`getPublicKey()`), and at login the authenticator data, client data and an ES256 signature. Passkeys are
/// stored in `passkeys.json` next to `web-password`, which is read on every use, so deleting the file turns
/// passwords back on without a restart. Same checks as the Windows app's `Passkeys.cs`.
final class PasskeyStore: @unchecked Sendable {
    private let lock = NSLock()
    private var challenges: [String: (type: String, rpId: String, expires: Date)] = [:]

    /// A missing file means no passkeys. An unreadable one counts as having passkeys, so passwords stay off.
    var hasPasskeys: Bool {
        guard let passkeys = try? load() else { return true }
        return !passkeys.isEmpty
    }

    func load() throws -> [StoredPasskey] {
        lock.lock()
        defer { lock.unlock() }
        return try loadLocked()
    }

    private func loadLocked() throws -> [StoredPasskey] {
        guard FileManager.default.fileExists(atPath: webPasskeysURL.path) else { return [] }
        return try JSONDecoder().decode([StoredPasskey].self, from: Data(contentsOf: webPasskeysURL))
    }

    /// A single-use challenge for `webauthn.create` or `webauthn.get` on `rpId`, valid for 2 minutes.
    func newChallenge(type: String, rpId: String) -> String {
        let challenge = base64URLEncode(SymmetricKey(size: .bits256).withUnsafeBytes { Data($0) })
        lock.lock()
        defer { lock.unlock() }
        let now = Date()
        challenges = challenges.filter { $0.value.expires > now }
        challenges[challenge] = (type, rpId, now.addingTimeInterval(120))
        return challenge
    }

    /// Checks a `navigator.credentials.create` result and stores the passkey. Returns an error message, or nil.
    func register(_ body: [String: Any], rpId: String) -> String? {
        guard let id = body["id"] as? String, !id.isEmpty, id.count <= 1024,
              let clientData = base64URLDecode(body["clientDataJSON"]),
              let authenticatorData = base64URLDecode(body["authenticatorData"]),
              let publicKey = base64URLDecode(body["publicKey"])
        else {
            return "Expected {id, clientDataJSON, authenticatorData, publicKey, publicKeyAlgorithm}"
        }
        guard (body["publicKeyAlgorithm"] as? Int) == -7 else { return "Only ES256 passkeys are supported" }
        if let error = checkClientData(clientData, type: "webauthn.create", rpId: rpId) { return error }
        if let error = checkAuthenticatorData(authenticatorData, rpId: rpId) { return error }
        guard (try? P256.Signing.PublicKey(derRepresentation: publicKey)) != nil else { return "Invalid public key" }

        lock.lock()
        defer { lock.unlock() }
        do {
            var passkeys = try loadLocked()
            guard !passkeys.contains(where: { $0.id == id }) else { return "That passkey is already registered" }
            passkeys.append(StoredPasskey(id: id, publicKey: base64URLEncode(publicKey), rpId: rpId, createdAt: Int64(Date().timeIntervalSince1970 * 1000)))
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
            try encoder.encode(passkeys).write(to: webPasskeysURL, options: .atomic)
            try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: webPasskeysURL.path)
        } catch {
            return "Could not save the passkey: \(error.localizedDescription)"
        }
        return nil
    }

    /// Checks a `navigator.credentials.get` result against the stored passkeys. Returns an error message, or nil.
    func verify(_ body: [String: Any], rpId: String) -> String? {
        guard let id = body["id"] as? String, !id.isEmpty,
              let clientData = base64URLDecode(body["clientDataJSON"]),
              let authenticatorData = base64URLDecode(body["authenticatorData"]),
              let signature = base64URLDecode(body["signature"])
        else {
            return "Expected {id, clientDataJSON, authenticatorData, signature}"
        }
        guard let passkey = ((try? load()) ?? []).first(where: { $0.id == id && $0.rpId == rpId }),
              let publicKeyData = base64URLDecode(passkey.publicKey),
              let publicKey = try? P256.Signing.PublicKey(derRepresentation: publicKeyData)
        else {
            return "Unknown passkey"
        }
        if let error = checkClientData(clientData, type: "webauthn.get", rpId: rpId) { return error }
        if let error = checkAuthenticatorData(authenticatorData, rpId: rpId) { return error }
        guard let ecdsaSignature = try? P256.Signing.ECDSASignature(derRepresentation: signature) else { return "Invalid signature" }
        // ES256 signs SHA-256(authenticatorData || SHA-256(clientDataJSON)); `isValidSignature` does the outer hash.
        let signed = authenticatorData + Data(SHA256.hash(data: clientData))
        return publicKey.isValidSignature(ecdsaSignature, for: signed) ? nil : "Invalid signature"
    }

    /// The type, a challenge this server issued for that type and RP ID (used up here), and the origin.
    private func checkClientData(_ clientDataJSON: Data, type: String, rpId: String) -> String? {
        guard let clientData = try? JSONSerialization.jsonObject(with: clientDataJSON) as? [String: Any] else {
            return "Invalid clientDataJSON"
        }
        guard clientData["type"] as? String == type else { return "Wrong clientData type" }
        let challenge = clientData["challenge"] as? String ?? ""
        lock.lock()
        let issued = challenges.removeValue(forKey: challenge)
        lock.unlock()
        guard let issued, issued.expires > Date(), issued.type == type, issued.rpId == rpId else {
            return "Unknown or expired challenge, try again"
        }
        guard clientData["origin"] as? String == "https://\(rpId)" else { return "Wrong origin" }
        return nil
    }

    /// `rpIdHash` (the first 32 bytes) must be SHA-256 of the RP ID, and the user-present flag must be set.
    private func checkAuthenticatorData(_ authenticatorData: Data, rpId: String) -> String? {
        let bytes = [UInt8](authenticatorData)
        guard bytes.count >= 37 else { return "Invalid authenticatorData" }
        guard Array(bytes[0..<32]) == Array(SHA256.hash(data: Data(rpId.utf8))) else { return "Wrong RP ID" }
        guard bytes[32] & 0x01 != 0 else { return "User not present" }
        return nil
    }
}

func base64URLEncode(_ data: Data) -> String {
    data.base64EncodedString()
        .replacingOccurrences(of: "+", with: "-")
        .replacingOccurrences(of: "/", with: "_")
        .replacingOccurrences(of: "=", with: "")
}

func base64URLDecode(_ value: Any?) -> Data? {
    guard var text = value as? String else { return nil }
    text = text.replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/")
    text += String(repeating: "=", count: (4 - text.count % 4) % 4)
    return Data(base64Encoded: text)
}

/// The HTTPS address `tailscale serve` gives this app, from `tailscale serve status --json`: the web handler on
/// port 443 that proxies `/` to the app's port. Rechecked at most once a minute until found, so `tailscale
/// serve` set up later is picked up.
final class TailscaleServe: @unchecked Sendable {
    static let shared = TailscaleServe()
    private let lock = NSLock()
    private var cachedURL: String?
    private var checkedAt = Date.distantPast

    /// The Mac App Store and standalone apps ship the CLI inside the app bundle; Homebrew installs `tailscale`.
    private let candidates = [
        "/Applications/Tailscale.app/Contents/MacOS/Tailscale",
        "/opt/homebrew/bin/tailscale",
        "/usr/local/bin/tailscale",
    ]

    var httpsURL: String? {
        lock.lock()
        defer { lock.unlock() }
        if cachedURL != nil || Date().timeIntervalSince(checkedAt) < 60 { return cachedURL }
        checkedAt = Date()
        guard let executable = candidates.first(where: { FileManager.default.isExecutableFile(atPath: $0) }) else { return nil }
        let result = runProcessWithStatus(executableURL: URL(fileURLWithPath: executable), arguments: ["serve", "status", "--json"])
        guard result.status == EXIT_SUCCESS,
              let status = try? JSONSerialization.jsonObject(with: Data(result.output.utf8)) as? [String: Any],
              let web = status["Web"] as? [String: Any]
        else {
            return nil
        }
        let targets = ["http://127.0.0.1:\(webServerPort)", "http://localhost:\(webServerPort)"]
        for (hostPort, value) in web where hostPort.hasSuffix(":443") {
            let proxy = ((value as? [String: Any])?["Handlers"] as? [String: Any])?["/"] as? [String: Any]
            if let target = (proxy?["Proxy"] as? String)?.trimmingCharacters(in: CharacterSet(charactersIn: "/")),
               targets.contains(target) {
                cachedURL = "https://\(hostPort.dropLast(4))"
                logEvent("tailscale serve url=\(cachedURL ?? "")")
            }
        }
        return cachedURL
    }
}
