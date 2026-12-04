// The optional gateway carries OpenSSH traffic to configured Codex hosts.
// It leaves SSH authentication and host-key verification with OpenSSH.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	sshPath    = "/v1/ssh/"
	chunkBytes = 32 * 1024
)

var (
	hostID  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
	tokenID = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)
)

type gatewayConfig struct {
	Listen   string            `json:"listen"`
	CertFile string            `json:"certFile"`
	KeyFile  string            `json:"keyFile"`
	Token    string            `json:"tokenFile"`
	Hosts    map[string]string `json:"hosts"`
}

func readToken(file string) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("read gateway token file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if !tokenID.MatchString(token) {
		return "", fmt.Errorf("gateway token must contain 32 to 128 letters, digits, hyphens or underscores")
	}
	return token, nil
}

func loadConfig(file string) (gatewayConfig, error) {
	cfg := gatewayConfig{Listen: "127.0.0.1:7366"}
	f, err := os.Open(file)
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, err
	}
	if cfg.CertFile == "" || cfg.KeyFile == "" || cfg.Token == "" || len(cfg.Hosts) == 0 {
		return cfg, fmt.Errorf("gateway configuration needs certFile, keyFile, tokenFile and at least one SSH host")
	}
	for id, address := range cfg.Hosts {
		host, port, err := net.SplitHostPort(address)
		n, portErr := strconv.Atoi(port)
		if !hostID.MatchString(id) || err != nil || host == "" || portErr != nil || n < 1 || n > 65535 {
			return cfg, fmt.Errorf("invalid SSH host entry %q", id)
		}
	}
	return cfg, nil
}

func gatewayHandler(hosts map[string]string, token string) http.Handler {
	expected := sha256.Sum256([]byte("Bearer " + token))
	upgrader := websocket.Upgrader{HandshakeTimeout: 8 * time.Second}
	dialer := net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
	slots := make(chan struct{}, 16)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+sshPath+"{host}", func(w http.ResponseWriter, r *http.Request) {
		provided := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(provided[:], expected[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "gateway authentication required", http.StatusUnauthorized)
			return
		}
		address, ok := hosts[r.PathValue("host")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if !websocket.IsWebSocketUpgrade(r) {
			http.Error(w, "WebSocket upgrade required", http.StatusBadRequest)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			http.Error(w, "gateway is busy", http.StatusServiceUnavailable)
			return
		}
		backend, err := dialer.DialContext(r.Context(), "tcp", address)
		if err != nil {
			http.Error(w, "SSH host unavailable", http.StatusBadGateway)
			return
		}
		defer backend.Close()
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		_ = forward(ws, backend, backend)
	})
	return mux
}

func forward(ws *websocket.Conn, input io.Reader, output io.Writer) error {
	ws.SetReadLimit(chunkBytes)
	finished := make(chan error, 2)
	go func() {
		buf := make([]byte, chunkBytes)
		for {
			n, err := input.Read(buf)
			if n > 0 {
				_ = ws.SetWriteDeadline(time.Now().Add(20 * time.Second))
				if writeErr := ws.WriteMessage(websocket.BinaryMessage, buf[:n]); writeErr != nil {
					finished <- writeErr
					return
				}
			}
			if err != nil {
				finished <- err
				return
			}
		}
	}()
	go func() {
		for {
			kind, reader, err := ws.NextReader()
			if err == nil && kind != websocket.BinaryMessage {
				err = fmt.Errorf("invalid SSH transport frame")
			}
			if err == nil {
				_, err = io.Copy(output, reader)
			}
			if err != nil {
				finished <- err
				return
			}
		}
	}()
	return <-finished
}

func dial(origin, id, tokenFile, caFile string) (*websocket.Conn, error) {
	address, err := url.Parse(origin)
	if err != nil || address.Scheme != "https" || address.Host == "" || address.User != nil ||
		(address.Path != "" && address.Path != "/") || address.Fragment != "" ||
		address.RawQuery != "" || address.ForceQuery || !hostID.MatchString(id) {
		return nil, fmt.Errorf("gateway dial needs an HTTPS origin and a configured host ID")
	}
	token, err := readToken(tokenFile)
	if err != nil {
		return nil, err
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		certificate, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read trusted gateway certificate: %w", err)
		}
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(certificate) {
			return nil, fmt.Errorf("invalid trusted gateway certificate")
		}
	}
	dialer := websocket.Dialer{TLSClientConfig: tlsConfig, HandshakeTimeout: 10 * time.Second}
	address.Scheme, address.Path, address.RawPath = "wss", sshPath+id, ""
	headers := http.Header{"Authorization": {"Bearer " + token}}
	ws, response, err := dialer.DialContext(context.Background(), address.String(), headers)
	if err != nil && response != nil {
		defer response.Body.Close()
		return nil, fmt.Errorf("gateway returned HTTP %d", response.StatusCode)
	}
	return ws, err
}

func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cw-connect-gateway serve --config FILE or dial --origin URL --host ID --token-file FILE")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "serve":
		file := flags.String("config", "", "gateway JSON file")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		cfg, err := loadConfig(*file)
		if err != nil {
			return err
		}
		token, err := readToken(cfg.Token)
		if err != nil {
			return err
		}
		server := http.Server{
			Addr: cfg.Listen, Handler: gatewayHandler(cfg.Hosts, token),
			ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 20 * time.Second,
			MaxHeaderBytes: 8 * 1024, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		}
		slog.Info("CW-Connect SSH gateway starting", "listen", cfg.Listen, "hosts", len(cfg.Hosts))
		return server.ListenAndServeTLS(cfg.CertFile, cfg.KeyFile)
	case "dial":
		origin := flags.String("origin", "", "HTTPS gateway origin")
		id := flags.String("host", "", "configured host ID")
		tokenFile := flags.String("token-file", "", "file containing the gateway token")
		caFile := flags.String("ca-file", "", "optional trusted private CA or gateway certificate")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		ws, err := dial(*origin, *id, *tokenFile, *caFile)
		if err != nil {
			return err
		}
		defer ws.Close()
		err = forward(ws, os.Stdin, os.Stdout)
		if err == io.EOF || websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
			return nil
		}
		return err
	default:
		return fmt.Errorf("unknown gateway command %q", args[0])
	}
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("CW-Connect SSH gateway", "error", err)
		os.Exit(1)
	}
}
