package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"
)

// storedPasskey is one entry of passkeys.json.
type storedPasskey struct {
	ID        string `json:"id"`
	PublicKey string `json:"publicKey"` // SPKI DER, base64url
	RPID      string `json:"rpId"`
	CreatedAt int64  `json:"createdAt"`
}

type challenge struct {
	kind    string // webauthn.create or webauthn.get
	rpID    string
	expires time.Time
}

// passkeyStore checks WebAuthn passkeys without CBOR: at registration the browser sends the public key as SPKI
// DER (`getPublicKey()`), and at login the authenticator data, client data and an ES256 signature. Passkeys are
// stored in passkeys.json next to web-password and read on every use, so deleting the file turns passwords back
// on without a restart.
type passkeyStore struct {
	mu         sync.Mutex
	challenges map[string]challenge
}

func newPasskeyStore() *passkeyStore { return &passkeyStore{challenges: map[string]challenge{}} }

func (s *passkeyStore) load() ([]storedPasskey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

func (s *passkeyStore) loadLocked() ([]storedPasskey, error) {
	data, err := os.ReadFile(passkeysFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var passkeys []storedPasskey
	if err := json.Unmarshal(data, &passkeys); err != nil {
		return nil, err
	}
	return passkeys, nil
}

// any reports whether passwords are off. An unreadable file counts as having passkeys.
func (s *passkeyStore) any() bool {
	passkeys, err := s.load()
	return err != nil || len(passkeys) > 0
}

// newChallenge is single use, valid for 2 minutes, and tied to a ceremony type and RP ID.
func (s *passkeyStore) newChallenge(kind, rpID string) string {
	random := make([]byte, 32)
	_, _ = rand.Read(random)
	value := base64URL(random)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for key, c := range s.challenges {
		if c.expires.Before(now) {
			delete(s.challenges, key)
		}
	}
	s.challenges[value] = challenge{kind, rpID, now.Add(2 * time.Minute)}
	return value
}

type registration struct {
	ID                 string `json:"id"`
	ClientDataJSON     string `json:"clientDataJSON"`
	AuthenticatorData  string `json:"authenticatorData"`
	PublicKey          string `json:"publicKey"`
	PublicKeyAlgorithm int    `json:"publicKeyAlgorithm"`
}

// register checks a `navigator.credentials.create` result and stores the passkey. It returns an error message,
// or "".
func (s *passkeyStore) register(body []byte, rpID, origin string) string {
	var r registration
	if json.Unmarshal(body, &r) != nil || r.ID == "" || len(r.ID) > 1024 {
		return "Expected {id, clientDataJSON, authenticatorData, publicKey, publicKeyAlgorithm}"
	}
	clientData, err1 := decodeBase64URL(r.ClientDataJSON)
	authenticatorData, err2 := decodeBase64URL(r.AuthenticatorData)
	publicKey, err3 := decodeBase64URL(r.PublicKey)
	if err1 != nil || err2 != nil || err3 != nil {
		return "Expected {id, clientDataJSON, authenticatorData, publicKey, publicKeyAlgorithm}"
	}
	if r.PublicKeyAlgorithm != -7 {
		return "Only ES256 passkeys are supported"
	}
	if message := s.checkClientData(clientData, "webauthn.create", rpID, origin); message != "" {
		return message
	}
	if message := checkAuthenticatorData(authenticatorData, rpID); message != "" {
		return message
	}
	if _, err := parseP256Key(publicKey); err != nil {
		return "Invalid public key"
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	passkeys, err := s.loadLocked()
	if err != nil {
		return "Could not read passkeys.json: " + err.Error()
	}
	for _, p := range passkeys {
		if p.ID == r.ID {
			return "That passkey is already registered"
		}
	}
	passkeys = append(passkeys, storedPasskey{r.ID, base64URL(publicKey), rpID, time.Now().UnixMilli()})
	data, _ := json.MarshalIndent(passkeys, "", "  ")
	if err := os.MkdirAll(dataDirectory(), 0o755); err != nil {
		return "Could not save the passkey: " + err.Error()
	}
	if err := os.WriteFile(passkeysFile(), data, 0o600); err != nil {
		return "Could not save the passkey: " + err.Error()
	}
	return ""
}

type assertion struct {
	ID                string `json:"id"`
	ClientDataJSON    string `json:"clientDataJSON"`
	AuthenticatorData string `json:"authenticatorData"`
	Signature         string `json:"signature"`
}

// verify checks a `navigator.credentials.get` result against the stored passkeys. It returns an error message,
// or "". The signature counter is ignored.
func (s *passkeyStore) verify(body []byte, rpID, origin string) string {
	var a assertion
	if json.Unmarshal(body, &a) != nil || a.ID == "" {
		return "Expected {id, clientDataJSON, authenticatorData, signature}"
	}
	clientData, err1 := decodeBase64URL(a.ClientDataJSON)
	authenticatorData, err2 := decodeBase64URL(a.AuthenticatorData)
	signature, err3 := decodeBase64URL(a.Signature)
	if err1 != nil || err2 != nil || err3 != nil {
		return "Expected {id, clientDataJSON, authenticatorData, signature}"
	}
	passkeys, _ := s.load()
	var key *ecdsa.PublicKey
	for _, p := range passkeys {
		if p.ID == a.ID && p.RPID == rpID {
			if der, err := decodeBase64URL(p.PublicKey); err == nil {
				key, _ = parseP256Key(der)
			}
		}
	}
	if key == nil {
		return "Unknown passkey"
	}
	if message := s.checkClientData(clientData, "webauthn.get", rpID, origin); message != "" {
		return message
	}
	if message := checkAuthenticatorData(authenticatorData, rpID); message != "" {
		return message
	}
	// ES256 signs SHA-256(authenticatorData || SHA-256(clientDataJSON)).
	clientHash := sha256.Sum256(clientData)
	digest := sha256.Sum256(append(append([]byte{}, authenticatorData...), clientHash[:]...))
	if !ecdsa.VerifyASN1(key, digest[:], signature) {
		return "Invalid signature"
	}
	return ""
}

// checkClientData checks the type, a challenge this server issued for that type and RP ID (used up here), and
// the origin.
func (s *passkeyStore) checkClientData(clientDataJSON []byte, kind, rpID, origin string) string {
	var clientData struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Origin    string `json:"origin"`
	}
	if json.Unmarshal(clientDataJSON, &clientData) != nil {
		return "Invalid clientDataJSON"
	}
	if clientData.Type != kind {
		return "Wrong clientData type"
	}
	s.mu.Lock()
	issued, found := s.challenges[clientData.Challenge]
	delete(s.challenges, clientData.Challenge)
	s.mu.Unlock()
	if !found || issued.expires.Before(time.Now()) || issued.kind != kind || issued.rpID != rpID {
		return "Unknown or expired challenge, try again"
	}
	if clientData.Origin != origin {
		return "Wrong origin"
	}
	return ""
}

// checkAuthenticatorData: rpIdHash (the first 32 bytes) must be SHA-256 of the RP ID, and the user-present flag
// must be set.
func checkAuthenticatorData(authenticatorData []byte, rpID string) string {
	if len(authenticatorData) < 37 {
		return "Invalid authenticatorData"
	}
	rpIDHash := sha256.Sum256([]byte(rpID))
	if !bytes.Equal(authenticatorData[:32], rpIDHash[:]) {
		return "Wrong RP ID"
	}
	if authenticatorData[32]&0x01 == 0 {
		return "User not present"
	}
	return ""
}

func parseP256Key(der []byte) (*ecdsa.PublicKey, error) {
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("expected a P-256 key")
	}
	return key, nil
}

func base64URL(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }

func decodeBase64URL(text string) ([]byte, error) {
	if text == "" {
		return nil, errors.New("empty")
	}
	return base64.RawURLEncoding.DecodeString(text)
}
