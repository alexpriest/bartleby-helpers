package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/coder/websocket"
)

// RemoteAuthGatewayURL is Discord's QR login gateway: the desktop and web clients' "Log in with
// QR code". The phone app scans the code, the person confirms on the phone, and the gateway hands
// this client a ticket it exchanges for a token. No password ever passes through the helper.
const RemoteAuthGatewayURL = "wss://remote-auth-gateway.discord.gg/?v=2"

// RemoteAuthQRPrefix is what the QR code encodes, before the fingerprint.
const RemoteAuthQRPrefix = "https://discord.com/ra/"

// RemoteAuthUser is who scanned the code, as the gateway reports it before the person confirms.
type RemoteAuthUser struct {
	ID            string
	Discriminator string
	Avatar        string
	Username      string
}

// RemoteAuthResult is a finished QR login.
type RemoteAuthResult struct {
	User  RemoteAuthUser
	Token string
}

// errRemoteAuthCancelled is the person pressing Cancel on the phone.
var errRemoteAuthCancelled = errors.New("the login was cancelled on the phone")

// RemoteAuth runs one QR login against the remote-auth gateway. It is written from the protocol
// as the Discord clients speak it:
//
//	server hello {heartbeat_interval, timeout_ms}
//	client init {encoded_public_key: base64 SPKI DER of a fresh RSA-2048 key}
//	server nonce_proof {encrypted_nonce}       RSA-OAEP(SHA-256) to that key
//	client nonce_proof {proof}                  base64url(SHA-256(nonce)), unpadded
//	server pending_remote_init {fingerprint}    the QR code is RemoteAuthQRPrefix + fingerprint
//	server pending_ticket {encrypted_user_payload}  "id:discriminator:avatar:username", once scanned
//	server pending_login {ticket}               once confirmed on the phone
//	POST /api/v9/users/@me/remote-auth/login {ticket} → {encrypted_token}, decrypted with the key
//	server cancel                               the person declined on the phone
//
// The client heartbeats {op: heartbeat} every interval and the server acks {op: heartbeat_ack}.
// The private key lives only in memory for the one attempt.
type RemoteAuth struct {
	// URL is the gateway; RemoteAuthGatewayURL unless a test points it at a fake.
	URL string
	// HTTP dials the websocket. It must speak HTTP/1.1.
	HTTP *http.Client
	// API exchanges the ticket. Its transport decides where discord.com really is.
	API *http.Client

	OnQR      func(url string)
	OnScanned func(user RemoteAuthUser)
}

type raPacket struct {
	Op                   string `json:"op"`
	HeartbeatInterval    int    `json:"heartbeat_interval,omitempty"`
	TimeoutMS            int    `json:"timeout_ms,omitempty"`
	EncodedPublicKey     string `json:"encoded_public_key,omitempty"`
	EncryptedNonce       string `json:"encrypted_nonce,omitempty"`
	Proof                string `json:"proof,omitempty"`
	Fingerprint          string `json:"fingerprint,omitempty"`
	EncryptedUserPayload string `json:"encrypted_user_payload,omitempty"`
	Ticket               string `json:"ticket,omitempty"`
}

// Run blocks until the login finishes, fails, times out, or ctx is cancelled.
func (ra *RemoteAuth) Run(ctx context.Context) (RemoteAuthResult, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return RemoteAuthResult{}, err
	}
	header := http.Header{}
	for k, v := range discordgo.DroidWSHeaders {
		header.Set(k, v)
	}
	url := ra.URL
	if url == "" {
		url = RemoteAuthGatewayURL
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, 30*time.Second)
	conn, _, err := websocket.Dial(dialCtx, url, &websocket.DialOptions{
		HTTPClient: ra.HTTP, HTTPHeader: header, CompressionMode: websocket.CompressionDisabled,
	})
	cancelDial()
	if err != nil {
		return RemoteAuthResult{}, fmt.Errorf("connect to Discord's QR login: %w", err)
	}
	defer conn.CloseNow()

	outer := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var writeMu sync.Mutex
	write := func(p raPacket) error {
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.Write(ctx, websocket.MessageText, raw)
	}

	var (
		user      RemoteAuthUser
		unacked   int
		unackedMu sync.Mutex
		expired   atomic.Bool
		failure   = make(chan error, 1)
	)
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			select {
			case hbErr := <-failure:
				return RemoteAuthResult{}, hbErr
			default:
			}
			if expired.Load() {
				return RemoteAuthResult{}, errors.New("the QR code expired before it was scanned")
			}
			if outer.Err() != nil {
				return RemoteAuthResult{}, outer.Err()
			}
			return RemoteAuthResult{}, fmt.Errorf("Discord's QR login closed: %w", err)
		}
		var p raPacket
		if err := json.Unmarshal(raw, &p); err != nil {
			return RemoteAuthResult{}, fmt.Errorf("unreadable QR login packet: %w", err)
		}
		switch p.Op {
		case "hello":
			if p.TimeoutMS > 0 {
				// The gateway's own timeout bounds the whole attempt: past it the code is dead.
				t := time.AfterFunc(time.Duration(p.TimeoutMS)*time.Millisecond, func() {
					expired.Store(true)
					cancel()
				})
				defer t.Stop()
			}
			if p.HeartbeatInterval > 0 {
				go func(every time.Duration) {
					t := time.NewTicker(every)
					defer t.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-t.C:
						}
						unackedMu.Lock()
						unacked++
						missed := unacked > 2
						unackedMu.Unlock()
						if missed {
							failure <- errors.New("Discord's QR login stopped answering")
							cancel()
							return
						}
						if err := write(raPacket{Op: "heartbeat"}); err != nil {
							return
						}
					}
				}(time.Duration(p.HeartbeatInterval) * time.Millisecond)
			}
			der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
			if err != nil {
				return RemoteAuthResult{}, err
			}
			if err := write(raPacket{Op: "init", EncodedPublicKey: base64.StdEncoding.EncodeToString(der)}); err != nil {
				return RemoteAuthResult{}, err
			}
		case "heartbeat_ack":
			unackedMu.Lock()
			unacked = 0
			unackedMu.Unlock()
		case "nonce_proof":
			nonce, err := raDecrypt(key, p.EncryptedNonce)
			if err != nil {
				return RemoteAuthResult{}, fmt.Errorf("decrypt nonce: %w", err)
			}
			sum := sha256.Sum256(nonce)
			if err := write(raPacket{Op: "nonce_proof", Proof: base64.RawURLEncoding.EncodeToString(sum[:])}); err != nil {
				return RemoteAuthResult{}, err
			}
		case "pending_remote_init":
			if p.Fingerprint == "" {
				return RemoteAuthResult{}, errors.New("Discord sent no QR fingerprint")
			}
			if ra.OnQR != nil {
				ra.OnQR(RemoteAuthQRPrefix + p.Fingerprint)
			}
		case "pending_ticket":
			payload, err := raDecrypt(key, p.EncryptedUserPayload)
			if err != nil {
				return RemoteAuthResult{}, fmt.Errorf("decrypt scanned user: %w", err)
			}
			user, err = parseRemoteAuthUser(string(payload))
			if err != nil {
				return RemoteAuthResult{}, err
			}
			if ra.OnScanned != nil {
				ra.OnScanned(user)
			}
		case "pending_login":
			if p.Ticket == "" {
				return RemoteAuthResult{}, errors.New("Discord sent no login ticket")
			}
			encrypted, err := exchangeRemoteAuthTicket(ctx, ra.API, p.Ticket)
			if err != nil {
				return RemoteAuthResult{}, err
			}
			token, err := raDecrypt(key, encrypted)
			if err != nil {
				return RemoteAuthResult{}, fmt.Errorf("decrypt token: %w", err)
			}
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return RemoteAuthResult{User: user, Token: string(token)}, nil
		case "cancel":
			return RemoteAuthResult{}, errRemoteAuthCancelled
		default:
			// An op this client does not know is not worth failing a login over.
		}
	}
}

func raDecrypt(key *rsa.PrivateKey, b64 string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	return rsa.DecryptOAEP(sha256.New(), nil, key, raw, nil)
}

func parseRemoteAuthUser(payload string) (RemoteAuthUser, error) {
	parts := strings.SplitN(payload, ":", 4)
	if len(parts) != 4 || parts[0] == "" {
		return RemoteAuthUser{}, fmt.Errorf("unreadable scanned user (%d fields)", len(parts))
	}
	return RemoteAuthUser{ID: parts[0], Discriminator: parts[1], Avatar: parts[2], Username: parts[3]}, nil
}

// exchangeRemoteAuthTicket trades the ticket for the encrypted token, with the same browser
// headers the gateway session uses.
func exchangeRemoteAuthTicket(ctx context.Context, client *http.Client, ticket string) (string, error) {
	body, _ := json.Marshal(map[string]string{"ticket": ticket})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, discordgo.EndpointRemoteAuthLogin, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	for k, v := range discordgo.DroidFetchHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("exchange login ticket: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Message     string   `json:"message"`
			CaptchaKey  []string `json:"captcha_key"`
			CaptchaSite string   `json:"captcha_sitekey"`
		}
		_ = json.Unmarshal(raw, &e)
		if len(e.CaptchaKey) > 0 || e.CaptchaSite != "" {
			return "", errors.New("Discord asked for a captcha, which this sign-in cannot show; try the token sign-in")
		}
		if e.Message != "" {
			return "", fmt.Errorf("exchange login ticket: %s (HTTP %d)", e.Message, resp.StatusCode)
		}
		return "", fmt.Errorf("exchange login ticket: HTTP %d", resp.StatusCode)
	}
	var out struct {
		EncryptedToken string `json:"encrypted_token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.EncryptedToken == "" {
		return "", errors.New("exchange login ticket: no token in Discord's answer")
	}
	return out.EncryptedToken, nil
}
