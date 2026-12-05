package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// openCodeSession creates an empty session in OpenCode 2's background service (`opencode2 api` starts it when it
// is stopped) and returns a link that opens it in OpenCode's web app over Tailscale. The link carries a fresh
// pairing token as `auth_token`, which the web app stores as that server's password and strips from the URL, so
// it works in a browser that never paired with this computer.
func openCodeSession(directory, title string) (string, string, error) {
	var info struct {
		URLs []string `json:"urls"`
	}
	if err := runOpenCodeJSON([]string{"api", "server.info"}, &info); err != nil {
		return "", "", err
	}
	var local, tailnet string
	for _, raw := range info.URLs {
		parsed, err := url.Parse(raw)
		if err != nil {
			continue
		}
		ip := net.ParseIP(parsed.Hostname())
		if ip == nil {
			continue
		}
		if ip.IsLoopback() && local == "" {
			local = strings.TrimSuffix(raw, "/")
		} else if !ip.IsLoopback() && isAllowedPeer(ip) && tailnet == "" {
			tailnet = strings.TrimSuffix(raw, "/")
		}
	}
	if tailnet == "" {
		return "", "", fmt.Errorf("OpenCode's background server has no Tailscale address (it lists %v). Run: opencode2 service set hostname 0.0.0.0 && opencode2 service restart", info.URLs)
	}
	if local == "" {
		local = tailnet
	}

	var pair struct {
		Code string `json:"code"`
	}
	if err := runOpenCodeJSON([]string{"api", "server.pair"}, &pair); err != nil {
		return "", "", err
	}
	if pair.Code == "" {
		return "", "", errors.New("opencode2 api server.pair returned no code")
	}
	var redeemed struct {
		Token string `json:"token"`
	}
	if err := openCodeRequest(http.MethodGet, local+"/auth/connect/"+url.PathEscape(pair.Code), "", nil, &redeemed); err != nil {
		return "", "", fmt.Errorf("redeeming an OpenCode pairing code failed: %w", err)
	}
	if redeemed.Token == "" {
		return "", "", errors.New("OpenCode's pairing code redeemed to an empty token")
	}

	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	body := map[string]any{"title": title, "location": map[string]any{"directory": directory}}
	if err := openCodeRequest(http.MethodPost, local+"/api/session", redeemed.Token, body, &created); err != nil {
		return "", "", fmt.Errorf("creating the OpenCode session failed: %w", err)
	}
	if created.Data.ID == "" {
		return "", "", errors.New("OpenCode created a session without an id")
	}

	// The web app keys the server it is served from by its origin, base64url-encoded, in session routes.
	serverKey := base64.RawURLEncoding.EncodeToString([]byte(tailnet))
	authToken := base64.StdEncoding.EncodeToString([]byte("opencode:" + redeemed.Token))
	link := fmt.Sprintf("%s/server/%s/session/%s?auth_token=%s", tailnet, serverKey, url.PathEscape(created.Data.ID), url.QueryEscape(authToken))
	return created.Data.ID, link, nil
}

func runOpenCodeJSON(args []string, value any) error {
	result := runOpenCode(args, "")
	command := "opencode2 " + strings.Join(args, " ")
	if result.status != 0 {
		return errors.New(result.failure(command))
	}
	if err := json.Unmarshal([]byte(result.output), value); err != nil {
		return fmt.Errorf("%s returned unexpected output: %s", command, strings.TrimSpace(result.output))
	}
	return nil
}

func openCodeRequest(method, target, password string, body any, value any) error {
	var reader io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequest(method, target, reader)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if password != "" {
		request.SetBasicAuth("opencode", password)
	}
	client := http.Client{Timeout: 15 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %d %s", method, target, response.StatusCode, strings.TrimSpace(string(data)))
	}
	return json.Unmarshal(data, value)
}
