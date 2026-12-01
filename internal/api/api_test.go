package api

import (
	"bticino-go-companion/internal/auth"
	"bticino-go-companion/internal/config"
	"bticino-go-companion/internal/core"
	"bticino-go-companion/internal/media"
	"bticino-go-companion/internal/signaling"
	"bticino-go-companion/internal/system"
	"bticino-go-companion/internal/wifi"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

func TestServer_EnvelopesAndBearer(t *testing.T) {
	t.Parallel()

	server, store := newTestServer(t)

	tests := []struct {
		name, method, path string
		status             int
		ok                 bool
	}{
		{"health", "GET", "/api/v3/health", 200, true},
		{"method", "POST", "/api/v3/health", 405, false},
		{"missing", "GET", "/api/v3/missing", 404, false},
		{"state unauthorized", "GET", "/api/v3/state", 401, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			request := httptest.NewRequestWithContext(context.Background(), test.method, test.path, nil)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)

			var body struct {
				OK    bool            `json:"ok"`
				Error json.RawMessage `json:"error"`
			}

			if response.Code != test.status {
				t.Fatalf("status = %d, want %d", response.Code, test.status)
			}

			if json.Unmarshal(response.Body.Bytes(), &body) != nil || body.OK != test.ok || (!test.ok && len(body.Error) == 0) {
				t.Fatalf("invalid envelope %s", response.Body.String())
			}
		})
	}

	token, err := auth.NewStore(store).RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v3/state", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != 200 {
		t.Fatalf("authorized state = %d", response.Code)
	}
}

func TestServer_Pair(t *testing.T) {
	t.Parallel()

	server, _ := newTestServer(t)
	challengeRequest := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/pair/challenge", nil)
	challengeRequest.RemoteAddr = "192.0.2.1:1234"
	challengeResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(challengeResponse, challengeRequest)

	var challenge struct {
		ChallengeID string `json:"challenge_id"`
	}
	if challengeResponse.Code != 201 || json.Unmarshal(challengeResponse.Body.Bytes(), &challenge) != nil {
		t.Fatalf("challenge response = %s", challengeResponse.Body.String())
	}

	claimCode, err := server.auth.InitialClaimCode()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/pair/claim", strings.NewReader(`{"challenge_id":"`+challenge.ChallengeID+`","claim_code":"`+claimCode+`"}`))
	request.RemoteAddr = "192.0.2.1:1234"
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	var claim struct {
		AccessToken string `json:"access_token"`
	}
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &claim) != nil || claim.AccessToken == "" {
		t.Fatalf("claim response = %s", response.Body.String())
	}
}

func TestServer_AuthStatusPublishesSafePairingState(t *testing.T) {
	t.Parallel()

	server, store := newTestServer(t)
	request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v3/auth/status", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	var status struct {
		InstanceID   string `json:"instance_id"`
		PairingState string `json:"pairing_state"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &status) != nil {
		t.Fatalf("auth status response = %d: %s", response.Code, response.Body.String())
	}

	if status.PairingState != string(config.PairingStateClaimable) {
		t.Fatalf("pairing state = %q, want claimable", status.PairingState)
	}

	if status.InstanceID != store.Snapshot().Auth.InstanceID {
		t.Fatalf("instance id = %q, want %q", status.InstanceID, store.Snapshot().Auth.InstanceID)
	}
}

func TestServer_RepairRecovery(t *testing.T) {
	t.Parallel()

	server, _ := newTestServer(t)

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	repair, _, err := server.auth.IssueRepairCode()
	if err != nil {
		t.Fatal(err)
	}

	withoutRepair := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/auth/recover", strings.NewReader(`{}`))
	withoutRepair.Header.Set("Authorization", "Bearer "+token)

	withoutRepairResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(withoutRepairResponse, withoutRepair)

	if withoutRepairResponse.Code != http.StatusUnauthorized {
		t.Fatalf("old bearer recovery status = %d: %s", withoutRepairResponse.Code, withoutRepairResponse.Body.String())
	}

	recoverRequest := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/auth/recover", strings.NewReader(`{"repair_code":"`+repair+`"}`))
	recoverResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(recoverResponse, recoverRequest)

	var recovered struct {
		AccessToken string `json:"access_token"`
	}
	if recoverResponse.Code != http.StatusOK || json.Unmarshal(recoverResponse.Body.Bytes(), &recovered) != nil || recovered.AccessToken == "" {
		t.Fatalf("recover bearer response = %s", recoverResponse.Body.String())
	}

	if server.auth.ValidateBearer(token) {
		t.Fatal("recovery did not replace bearer")
	}
}

type pairLocalResponse struct {
	DeviceID        string `json:"device_id"`
	InstanceID      string `json:"instance_id"`
	PairingState    string `json:"pairing_state"`
	ClaimCode       string `json:"claim_code"`
	RepairCode      string `json:"repair_code"`
	RepairExpiresAt string `json:"repair_expires_at"`
	Error           struct {
		Code string `json:"code"`
	} `json:"error"`
}

func TestServer_PairLocal(t *testing.T) {
	t.Parallel()

	owner := `{"owner":{"username":"owner","password":"correct-horse"}}`

	t.Run("hidden from the network", func(t *testing.T) {
		t.Parallel()

		server, _ := newTestServer(t)
		response, body := pairLocal(t, server, "192.0.2.1:1234", owner)

		if response.Code != http.StatusNotFound || body.Error.Code != "not_found" {
			t.Fatalf("remote pair/local = %d: %s", response.Code, response.Body.String())
		}
	})

	t.Run("setup required sets the owner and opens the claim", func(t *testing.T) {
		t.Parallel()

		server, store := newSetupRequiredTestServer(t)
		response, body := pairLocal(t, server, "127.0.0.1:5555", owner)

		want, err := server.auth.InitialClaimCode()
		if err != nil {
			t.Fatal(err)
		}

		cfg := store.Snapshot()
		if response.Code != http.StatusOK || body.PairingState != "claimable" || body.ClaimCode != want {
			t.Fatalf("pair/local = %d: %s", response.Code, response.Body.String())
		}

		if body.DeviceID != cfg.Companion.DeviceID || body.InstanceID != cfg.Auth.InstanceID {
			t.Fatalf("identity = %q/%q, want %q/%q", body.DeviceID, body.InstanceID, cfg.Companion.DeviceID, cfg.Auth.InstanceID)
		}

		if cfg.WebUI.AdminUsername != "owner" {
			t.Fatalf("admin username = %q, want owner", cfg.WebUI.AdminUsername)
		}
	})

	t.Run("setup required refuses a missing or invalid owner", func(t *testing.T) {
		t.Parallel()

		for _, request := range []string{`{}`, `{"owner":{"username":"owner","password":"companion"}}`} {
			server, store := newSetupRequiredTestServer(t)
			response, body := pairLocal(t, server, "127.0.0.1:5555", request)

			if response.Code != http.StatusBadRequest || body.Error.Code != "invalid_owner" {
				t.Fatalf("pair/local %s = %d: %s", request, response.Code, response.Body.String())
			}

			if state := store.Snapshot().Auth.PairingState; state != config.PairingStateSetupRequired {
				t.Fatalf("pairing state after %s = %q, want setup_required", request, state)
			}
		}
	})

	t.Run("claimable returns the claim code and ignores the owner", func(t *testing.T) {
		t.Parallel()

		server, store := newTestServer(t)
		response, body := pairLocal(t, server, "[::1]:5555", owner)

		want, err := server.auth.InitialClaimCode()
		if err != nil {
			t.Fatal(err)
		}

		if response.Code != http.StatusOK || body.PairingState != "claimable" || body.ClaimCode != want {
			t.Fatalf("pair/local = %d: %s", response.Code, response.Body.String())
		}

		if store.Snapshot().WebUI.AdminUsername != "" {
			t.Fatal("pair/local set an owner on a claimable companion")
		}
	})

	t.Run("claimed issues a repair code that recovers the bearer", func(t *testing.T) {
		t.Parallel()

		server, _ := newTestServer(t)
		if _, err := server.auth.RotateBearer(); err != nil {
			t.Fatal(err)
		}

		response, body := pairLocal(t, server, "127.0.0.1:5555", `{}`)
		if response.Code != http.StatusOK || body.PairingState != "claimed" || body.RepairCode == "" {
			t.Fatalf("pair/local = %d: %s", response.Code, response.Body.String())
		}

		if _, err := time.Parse(time.RFC3339, body.RepairExpiresAt); err != nil {
			t.Fatalf("repair_expires_at = %q: %v", body.RepairExpiresAt, err)
		}

		if _, err := server.auth.RecoverBearer(body.RepairCode); err != nil {
			t.Fatalf("recover with the local repair code: %v", err)
		}
	})

	t.Run("other methods look like an unknown route", func(t *testing.T) {
		t.Parallel()

		server, _ := newTestServer(t)

		for _, remoteAddr := range []string{"192.0.2.1:1234", "127.0.0.1:5555"} {
			request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v3/pair/local", nil)
			request.RemoteAddr = remoteAddr
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)

			if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), `"not_found"`) {
				t.Fatalf("GET pair/local from %s = %d: %s", remoteAddr, response.Code, response.Body.String())
			}
		}
	})

	t.Run("a pairing error is a conflict", func(t *testing.T) {
		t.Parallel()

		server, store := newTestServer(t)
		if err := store.Update(func(cfg *config.Config) error {
			cfg.Auth.PairingState = config.PairingStateError
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		response, body := pairLocal(t, server, "127.0.0.1:5555", `{}`)
		if response.Code != http.StatusConflict || body.Error.Code != "pairing_error" {
			t.Fatalf("pair/local = %d: %s", response.Code, response.Body.String())
		}
	})

	t.Run("an IPv4-mapped loopback peer is accepted", func(t *testing.T) {
		t.Parallel()

		server, _ := newTestServer(t)

		response, body := pairLocal(t, server, "[::ffff:127.0.0.1]:5555", `{}`)
		if response.Code != http.StatusOK || body.PairingState != "claimable" {
			t.Fatalf("pair/local = %d: %s", response.Code, response.Body.String())
		}
	})

	t.Run("a malformed peer address is hidden", func(t *testing.T) {
		t.Parallel()

		server, _ := newTestServer(t)

		response, body := pairLocal(t, server, "not-an-address", `{}`)
		if response.Code != http.StatusNotFound || body.Error.Code != "not_found" {
			t.Fatalf("pair/local = %d: %s", response.Code, response.Body.String())
		}
	})
}

func pairLocal(t *testing.T, server *Server, remoteAddr, body string) (*httptest.ResponseRecorder, pairLocalResponse) {
	t.Helper()

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/pair/local", strings.NewReader(body))
	request.RemoteAddr = remoteAddr
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	var decoded pairLocalResponse
	if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode pair/local response %q: %v", response.Body.String(), err)
	}

	return response, decoded
}

func TestParseMessage(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		message string
		wantErr bool
	}{{`{"type":"ping","id":"ping-1"}`, false}, {`{"type":"command","id":"state-1","action":"state.get"}`, true}, {`{"type":"state"}`, true}} {
		_, err := ParseMessage([]byte(test.message))
		if (err != nil) != test.wantErr {
			t.Fatalf("ParseMessage(%s) = %v", test.message, err)
		}
	}
}

func TestServer_WebSocket(t *testing.T) {
	t.Parallel()

	server, store := newTestServer(t)

	token, err := auth.NewStore(store).RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()

	connection, bufferedReader, _, err := (ws.Dialer{Header: ws.HandshakeHeaderHTTP(http.Header{"Authorization": []string{"Bearer " + token}})}).Dial(context.Background(), "ws"+strings.TrimPrefix(httpServer.URL, "http")+"/api/v3/ws")
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()

	reader := io.Reader(connection)
	if bufferedReader != nil {
		reader = bufferedReader
	}

	transport := struct {
		io.Reader
		io.Writer
	}{Reader: reader, Writer: connection}

	assertMessage(t, transport, "state", "")

	if wsutil.WriteClientText(connection, []byte(`{"type":"ping","id":"ping-1"}`)) != nil {
		t.Fatal("write ping")
	}

	assertMessage(t, transport, "pong", "ping-1")
}

func TestServer_StateIncludesPublicEntrypoints(t *testing.T) {
	t.Parallel()

	server, store := newTestServer(t)

	token, err := auth.NewStore(store).RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v3/state", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	var body struct {
		State struct {
			Entrypoints []struct {
				ID           string `json:"id"`
				Label        string `json:"label"`
				DevAddr      string `json:"devaddr"`
				Capabilities struct {
					Unlock bool `json:"unlock"`
				} `json:"capabilities"`
			} `json:"entrypoints"`
		} `json:"state"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil {
		t.Fatalf("state response = %s", response.Body.String())
	}

	if len(body.State.Entrypoints) != 1 || body.State.Entrypoints[0].ID != "main" || !body.State.Entrypoints[0].Capabilities.Unlock || body.State.Entrypoints[0].DevAddr != "" {
		t.Fatalf("entrypoints = %#v", body.State.Entrypoints)
	}
}

func TestServer_UnlockEntrypoint(t *testing.T) {
	t.Parallel()

	server, store := newTestServer(t)
	control := &unlockRecorder{}
	server.SetEntrypoints(control)

	token, err := auth.NewStore(store).RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/entrypoints/main/unlock", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK || control.entrypoint != "main" {
		t.Fatalf("unlock response = %d, entrypoint = %q", response.Code, control.entrypoint)
	}

	request = httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/entrypoints/missing/unlock", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown entrypoint response = %d", response.Code)
	}
}

func TestServer_WebRTCContract(t *testing.T) {
	server, _ := newTestServer(t)
	control := &webRTCRecorder{answer: "answer-sdp"}
	server.SetWebRTC(control)

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()

	connection, bufferedReader, _, err := (ws.Dialer{Header: ws.HandshakeHeaderHTTP(http.Header{"Authorization": []string{"Bearer " + token}})}).Dial(context.Background(), "ws"+strings.TrimPrefix(httpServer.URL, "http")+"/api/v3/webrtc/ws")
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()

	reader := io.Reader(connection)
	if bufferedReader != nil {
		reader = bufferedReader
	}

	transport := struct {
		io.Reader
		io.Writer
	}{Reader: reader, Writer: connection}
	write := func(message string) map[string]any {
		t.Helper()

		if err := wsutil.WriteClientText(connection, []byte(message)); err != nil {
			t.Fatal(err)
		}

		data, err := wsutil.ReadServerText(transport)
		if err != nil {
			t.Fatal(err)
		}

		var response map[string]any
		if err := json.Unmarshal(data, &response); err != nil {
			t.Fatal(err)
		}

		return response
	}

	offer := write(`{"type":"offer","id":"session-1","payload":{"session_id":"session-1","entrypoint_id":"main","origin":"native_camera","offer_sdp":"offer-sdp"}}`)
	if offer["type"] != "answer" || control.sessionID != "session-1" || control.entrypointID != "main" || control.offerSDP != "offer-sdp" {
		t.Fatalf("offer response = %#v, call = %#v", offer, control)
	}

	candidate := write(`{"type":"candidate","id":"session-1","payload":{"session_id":"session-1","candidate":{"candidate":"candidate:1 1 udp 1 192.0.2.1 12345 typ host","sdpMid":"0","sdpMLineIndex":0,"usernameFragment":"ufrag"}}}`)
	if candidate["type"] != "ack" || control.candidateSessionID != "session-1" || control.candidate.Candidate == "" {
		t.Fatalf("candidate response = %#v, call = %#v", candidate, control)
	}

	closeMessage := write(`{"type":"close","id":"session-1","payload":{"session_id":"session-1","reason":"test"}}`)
	if closeMessage["type"] != "ack" || control.closed != "session-1" {
		t.Fatalf("close response = %#v, call = %#v", closeMessage, control)
	}

	offer = write(`{"type":"offer","id":"session-2","payload":{"session_id":"session-2","entrypoint_id":"main","origin":"native_camera","offer_sdp":"offer-sdp"}}`)
	if offer["type"] != "answer" {
		t.Fatalf("second offer response = %#v", offer)
	}

	leaveMessage := write(`{"type":"close","id":"session-2","payload":{"session_id":"session-2","reason":"answered_elsewhere","leave":true}}`)
	if leaveMessage["type"] != "ack" || control.left != "session-2" || control.closed != "session-1" {
		t.Fatalf("leave response = %#v, call = %#v", leaveMessage, control)
	}
}

func TestServer_WebRTCDoesNotSendLocalCandidatesOutOfBand(t *testing.T) {
	server, _ := newTestServer(t)
	server.SetWebRTC(&webRTCRecorder{answer: "answer-sdp", localCandidates: []*media.ICECandidate{{Candidate: "candidate:1"}, nil}})

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()

	connection, bufferedReader, _, err := (ws.Dialer{Header: ws.HandshakeHeaderHTTP(http.Header{"Authorization": []string{"Bearer " + token}})}).Dial(context.Background(), "ws"+strings.TrimPrefix(httpServer.URL, "http")+"/api/v3/webrtc/ws")
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()

	reader := io.Reader(connection)
	if bufferedReader != nil {
		reader = bufferedReader
	}

	transport := struct {
		io.Reader
		io.Writer
	}{Reader: reader, Writer: connection}
	write := func(payload string) map[string]any {
		t.Helper()

		if err := wsutil.WriteClientText(connection, []byte(payload)); err != nil {
			t.Fatal(err)
		}

		data, err := wsutil.ReadServerText(transport)
		if err != nil {
			t.Fatal(err)
		}

		var response map[string]any
		if err := json.Unmarshal(data, &response); err != nil {
			t.Fatal(err)
		}

		return response
	}

	answer := write(`{"type":"offer","id":"session-1","payload":{"session_id":"session-1","entrypoint_id":"main","origin":"native_camera","offer_sdp":"offer-sdp"}}`)
	if answer["type"] != "answer" {
		t.Fatalf("offer response type = %q, want answer", answer["type"])
	}

	ack := write(`{"type":"candidate","id":"session-1","payload":{"session_id":"session-1","candidate":{"candidate":"candidate:1"}}}`)
	if ack["type"] != "ack" {
		t.Fatalf("candidate response type = %q, want ack", ack["type"])
	}
}

func TestServer_WebRTCTrickleSendsLocalCandidates(t *testing.T) {
	server, _ := newTestServer(t)
	server.SetWebRTC(&webRTCRecorder{answer: "answer-sdp", localCandidates: []*media.ICECandidate{{Candidate: "candidate:1"}, nil}})

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()

	connection, bufferedReader, _, err := (ws.Dialer{Header: ws.HandshakeHeaderHTTP(http.Header{"Authorization": []string{"Bearer " + token}})}).Dial(context.Background(), "ws"+strings.TrimPrefix(httpServer.URL, "http")+"/api/v3/webrtc/ws")
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()

	reader := io.Reader(connection)
	if bufferedReader != nil {
		reader = bufferedReader
	}

	transport := struct {
		io.Reader
		io.Writer
	}{Reader: reader, Writer: connection}

	if err := wsutil.WriteClientText(connection, []byte(`{"type":"offer","id":"session-1","payload":{"session_id":"session-1","entrypoint_id":"main","origin":"bticino_card","offer_sdp":"offer-sdp","trickle":true}}`)); err != nil {
		t.Fatal(err)
	}

	read := func() Message {
		t.Helper()

		data, err := wsutil.ReadServerText(transport)
		if err != nil {
			t.Fatal(err)
		}

		var message Message
		if err := json.Unmarshal(data, &message); err != nil {
			t.Fatal(err)
		}

		return message
	}

	candidate := read()

	var payload webrtcCandidatePayload
	if err := json.Unmarshal(candidate.Payload, &payload); err != nil {
		t.Fatal(err)
	}

	if candidate.Type != "candidate" || candidate.ID != "session-1" || payload.SessionID != "session-1" || payload.Candidate.Candidate != "candidate:1" {
		t.Fatalf("candidate message = %#v, payload = %#v", candidate, payload)
	}

	// The end of gathering, a nil candidate, sends nothing: the answer is next.
	if answer := read(); answer.Type != "answer" {
		t.Fatalf("message after the candidate = %#v, want the answer", answer)
	}
}

func TestServer_WebRTCTrickleTellsASourceFailure(t *testing.T) {
	server, _ := newTestServer(t)
	server.SetWebRTC(&webRTCRecorder{answer: "answer-sdp", sourceFailure: errors.New("sip refused")})

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()

	connection, bufferedReader, _, err := (ws.Dialer{Header: ws.HandshakeHeaderHTTP(http.Header{"Authorization": []string{"Bearer " + token}})}).Dial(context.Background(), "ws"+strings.TrimPrefix(httpServer.URL, "http")+"/api/v3/webrtc/ws")
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()

	reader := io.Reader(connection)
	if bufferedReader != nil {
		reader = bufferedReader
	}

	transport := struct {
		io.Reader
		io.Writer
	}{Reader: reader, Writer: connection}

	if err := wsutil.WriteClientText(connection, []byte(`{"type":"offer","id":"session-1","payload":{"session_id":"session-1","entrypoint_id":"main","origin":"bticino_card","offer_sdp":"offer-sdp","trickle":true}}`)); err != nil {
		t.Fatal(err)
	}

	data, err := wsutil.ReadServerText(transport)
	if err != nil {
		t.Fatal(err)
	}

	var message Message
	if err := json.Unmarshal(data, &message); err != nil {
		t.Fatal(err)
	}

	var payload map[string]string
	if err := json.Unmarshal(message.Payload, &payload); err != nil {
		t.Fatal(err)
	}

	if message.Type != "source_failed" || message.ID != "session-1" || payload["session_id"] != "session-1" || payload["code"] != "source_failed" || payload["message"] != "sip refused" {
		t.Fatalf("message = %#v, payload = %#v", message, payload)
	}
}

func TestServer_VoicemailRefresh(t *testing.T) {
	server, _ := newTestServer(t)
	called := false

	server.SetVoicemailRefresh(func(context.Context) (bool, error) {
		called = true
		return false, nil
	})

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/voicemail/refresh", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	var body struct {
		OK        bool `json:"ok"`
		Available bool `json:"available"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil || !body.OK || body.Available || !called {
		t.Fatalf("refresh response = %d: %s", response.Code, response.Body.String())
	}
}

func TestServer_SnapshotRing(t *testing.T) {
	server, _ := newTestServer(t)
	server.SetSnapshot(snapshotRecorder{ring: []byte{0xff, 0xd8, 2, 0xff, 0xd9}})

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodGet, "/api/v3/entrypoints/main/snapshot/ring.jpg", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "image/jpeg" || response.Body.String() != string([]byte{0xff, 0xd8, 2, 0xff, 0xd9}) {
		t.Fatalf("ring snapshot response = %d, headers = %#v, body = %v", response.Code, response.Header(), response.Body.Bytes())
	}
}

func TestServer_StateCarriesSnapshotTimes(t *testing.T) {
	server, store := newTestServer(t)
	ringAt := time.Date(2026, 10, 22, 9, 30, 0, 123456789, time.UTC)
	server.SetSnapshot(snapshotRecorder{ringAt: ringAt})

	token, err := auth.NewStore(store).RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v3/state", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	var body struct {
		State struct {
			Entrypoints []map[string]any `json:"entrypoints"`
		} `json:"state"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil || len(body.State.Entrypoints) != 1 {
		t.Fatalf("state response = %s", response.Body.String())
	}

	entrypoint := body.State.Entrypoints[0]
	if got := entrypoint["ring_snapshot_updated_at"]; got != "2026-10-22T09:30:00.123Z" {
		t.Fatalf("ring_snapshot_updated_at = %#v, want 2026-10-22T09:30:00.123Z", got)
	}

	if _, present := entrypoint["snapshot_updated_at"]; present {
		t.Fatalf("snapshot_updated_at = %#v, want it omitted when there is no snapshot", entrypoint["snapshot_updated_at"])
	}
}

func TestServer_SnapshotLatest(t *testing.T) {
	server, _ := newTestServer(t)
	server.SetSnapshot(snapshotRecorder{image: []byte{0xff, 0xd8, 1, 0xff, 0xd9}})

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodGet, "/api/v3/entrypoints/main/snapshot/latest.jpg", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "image/jpeg" || response.Body.String() != string([]byte{0xff, 0xd8, 1, 0xff, 0xd9}) {
		t.Fatalf("snapshot response = %d, headers = %#v, body = %v", response.Code, response.Header(), response.Body.Bytes())
	}

	server.SetSnapshot(snapshotRecorder{err: media.ErrSnapshotNotFound})

	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusNotFound {
		t.Fatalf("missing snapshot response = %d", response.Code)
	}
}

func TestServer_SystemRebootRespondsBeforeTerminalError(t *testing.T) {
	t.Parallel()

	server, _ := newTestServer(t)
	logs := &signalWriter{written: make(chan struct{})}
	server.logger = slog.New(slog.NewTextHandler(logs, nil))
	runtime := &runtimeRecorder{rebootErr: errors.New("shutdown failed"), rebooted: make(chan struct{})}
	server.SetRuntime(runtime)

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/system/reboot", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("reboot response = %d: %s", response.Code, response.Body.String())
	}

	select {
	case <-runtime.rebooted:
	case <-time.After(time.Second):
		t.Fatal("reboot was not called")
	}

	deadline := time.Now().Add(time.Second)
	for strings.Count(logs.String(), "system reboot failed") != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	if strings.Count(logs.String(), "system reboot failed") != 1 {
		t.Fatalf("reboot logs = %q", logs.String())
	}
}

func TestServer_StateRebootRequiresAvailableRuntime(t *testing.T) {
	t.Parallel()

	server, _ := newTestServer(t)
	server.SetRuntime(&runtimeRecorder{})

	if server.currentPayload().SystemControl.RebootEnabled {
		t.Fatal("reboot should not be enabled without an available adapter")
	}
}

func TestServer_SystemRebootRespectsConfig(t *testing.T) {
	t.Parallel()

	server, store := newTestServer(t)
	server.SetRuntime(&runtimeRecorder{available: true})

	if err := store.Update(func(cfg *config.Config) error {
		cfg.System.RebootEnabled = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/system/reboot", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusConflict {
		t.Fatalf("reboot response = %d: %s", response.Code, response.Body.String())
	}
}

func TestServer_SystemServiceRestartAcknowledgesBeforeRestart(t *testing.T) {
	t.Parallel()

	server, store := newTestServer(t)
	runtime := &runtimeRecorder{restarted: make(chan string, 1)}
	server.SetRuntime(runtime)

	if err := store.Update(func(cfg *config.Config) error {
		cfg.System.Services = map[string]config.Service{
			"companion": {Enabled: true, Exposed: true},
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/system/services/companion/restart", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusAccepted {
		t.Fatalf("restart response = %d: %s", response.Code, response.Body.String())
	}

	select {
	case service := <-runtime.restarted:
		if service != "companion" {
			t.Fatalf("restarted service = %q, want companion", service)
		}
	case <-time.After(time.Second):
		t.Fatal("service restart was not called")
	}
}

func TestServer_SlowClientWriteFailureDisconnects(t *testing.T) {
	t.Parallel()

	server, _ := newTestServer(t)
	server.clients.add(&client{conn: failingConn{}})
	server.BroadcastState()

	if len(server.clients.all()) != 0 {
		t.Fatal("failed client remained registered")
	}
}

// While the publisher holds the state back, a broadcast from elsewhere (a ring
// clip saved, a doorbell picture) sends nothing: it would show the clients
// the ring the hold hides as ended.
func TestServer_BroadcastStateWaitsForTheStateHold(t *testing.T) {
	t.Parallel()

	server, _ := newTestServer(t)

	var held atomic.Bool

	held.Store(true)
	server.SetStateHold(held.Load)
	server.clients.add(&client{conn: failingConn{}})
	server.BroadcastState()

	if len(server.clients.all()) != 1 {
		t.Fatal("the state was written while held")
	}

	held.Store(false)
	server.BroadcastState()

	if len(server.clients.all()) != 0 {
		t.Fatal("the state was not written once the hold ended")
	}
}

func TestServer_CloseWebSocketsClosesStateAndWebRTCConnections(t *testing.T) {
	t.Parallel()

	server, _ := newTestServer(t)
	stateConn, statePeer := net.Pipe()
	webrtcConn, webrtcPeer := net.Pipe()

	defer statePeer.Close()
	defer webrtcPeer.Close()

	server.clients.add(&client{conn: stateConn})
	server.webrtcClients.add(&client{conn: webrtcConn})

	server.CloseWebSockets()

	for _, peer := range []net.Conn{statePeer, webrtcPeer} {
		if _, err := peer.Write([]byte("x")); err == nil {
			t.Fatal("websocket peer remained connected")
		}
	}
}

type fakeCallControl struct {
	answers   int
	hangups   int
	answerErr error
}

func (c *fakeCallControl) Answer(context.Context) error {
	c.answers++
	return c.answerErr
}

func (c *fakeCallControl) Hangup(context.Context) error {
	c.hangups++
	return nil
}

func TestCallAnswerRoute(t *testing.T) {
	t.Parallel()

	server, _ := newTestServer(t)
	call := &fakeCallControl{}
	server.SetCall(call)

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/call/answer", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", response.Code, response.Body.String())
	}

	if call.answers != 1 {
		t.Fatalf("answers = %d, want 1", call.answers)
	}
}

func TestCallAnswerConflictWhenCallGone(t *testing.T) {
	t.Parallel()

	server, _ := newTestServer(t)
	server.SetCall(&fakeCallControl{answerErr: signaling.ErrNoIncomingDialog})

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/call/answer", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", response.Code, response.Body.String())
	}
}

func TestCallHangupRoute(t *testing.T) {
	t.Parallel()

	server, _ := newTestServer(t)
	call := &fakeCallControl{}
	server.SetCall(call)

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/call/hangup", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", response.Code, response.Body.String())
	}

	if call.hangups != 1 {
		t.Fatalf("hangups = %d, want 1", call.hangups)
	}
}

func TestCallRoutesUnavailableWithoutController(t *testing.T) {
	t.Parallel()

	server, _ := newTestServer(t)

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/call/answer", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Code)
	}
}

func assertMessage(t *testing.T, reader io.ReadWriter, expectedType, expectedID string) {
	t.Helper()

	data, _, err := wsutil.ReadServerData(reader)
	if err != nil {
		t.Fatal(err)
	}

	var message Message
	if json.Unmarshal(data, &message) != nil || message.Type != expectedType || message.ID != expectedID {
		t.Fatalf("message = %s", data)
	}
}

func newTestServer(t *testing.T) (*Server, *config.Store) {
	t.Helper()

	server, store := newSetupRequiredTestServer(t)
	if err := store.Update(func(cfg *config.Config) error {
		cfg.WebUI.SessionSecret = "test-session-secret"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := server.auth.StartInitialClaim(); err != nil {
		t.Fatal(err)
	}

	return server, store
}

func newSetupRequiredTestServer(t *testing.T) (*Server, *config.Store) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yaml")
	if _, err := config.Create(path, config.Metadata{Model: "C300X", MAC: "00:11:22:33:44:55"}); err != nil {
		t.Fatal(err)
	}

	store, err := config.Open(path)
	if err != nil {
		t.Fatal(err)
	}

	return NewServer(auth.NewStore(store), store, core.NewProjector(), slog.New(slog.DiscardHandler)), store
}

type failingConn struct{}

// An unlock refused while the intercom restarts answers 503 with the reason,
// which Home Assistant shows to the user.
func TestServer_UnlockWhileTheIntercomIsUnavailable(t *testing.T) {
	t.Parallel()

	server, store := newTestServer(t)
	server.SetEntrypoints(failingUnlock{err: core.ErrIntercomUnavailable})

	token, err := auth.NewStore(store).RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v3/entrypoints/main/unlock", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "intercom_unavailable") {
		t.Fatalf("unlock response = %d: %s", response.Code, response.Body.String())
	}
}

type failingUnlock struct{ err error }

func (f failingUnlock) Unlock(context.Context, core.EntrypointID) error { return f.err }

type unlockRecorder struct {
	entrypoint core.EntrypointID
}

type snapshotRecorder struct {
	image, ring      []byte
	err              error
	latestAt, ringAt time.Time
}

func (r snapshotRecorder) Latest(string) ([]byte, error)     { return r.image, r.err }
func (r snapshotRecorder) LatestRing(string) ([]byte, error) { return r.ring, r.err }
func (r snapshotRecorder) UpdatedAt(string) (time.Time, time.Time) {
	return r.latestAt, r.ringAt
}

type webRTCRecorder struct {
	answer                            string
	sessionID, entrypointID, offerSDP string
	closed, left                      string
	candidateSessionID                string
	candidate                         media.ICECandidate
	localCandidates                   []*media.ICECandidate
	iceServers                        []media.ICEServer
	sourceFailure                     error
}

func (r *webRTCRecorder) Offer(_ context.Context, sessionID, entrypointID, offerSDP string, iceServers []media.ICEServer, trickle *media.OfferTrickle) (string, error) {
	r.sessionID, r.entrypointID, r.offerSDP = sessionID, entrypointID, offerSDP
	r.iceServers = iceServers
	if trickle != nil {
		for _, candidate := range r.localCandidates {
			trickle.Candidate(candidate)
		}

		if r.sourceFailure != nil {
			trickle.SourceFailed(r.sourceFailure)
		}
	}

	return r.answer, nil
}

func (r *webRTCRecorder) AddICECandidate(sessionID string, candidate media.ICECandidate) error {
	r.candidateSessionID, r.candidate = sessionID, candidate
	return nil
}

func (r *webRTCRecorder) Close(sessionID string) error {
	r.closed = sessionID
	return nil
}

func (r *webRTCRecorder) Leave(sessionID string) error {
	r.left = sessionID
	return nil
}

func (r *unlockRecorder) Unlock(_ context.Context, id core.EntrypointID) error {
	r.entrypoint = id
	return nil
}

type runtimeRecorder struct {
	available bool
	rebootErr error
	rebooted  chan struct{}
	restarted chan string
	once      sync.Once
}

type signalWriter struct {
	mu      sync.Mutex
	value   strings.Builder
	written chan struct{}
	once    sync.Once
}

func (w *signalWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	n, err := w.value.Write(data)
	w.once.Do(func() { close(w.written) })

	return n, err
}

func (w *signalWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.value.String()
}

func (r *runtimeRecorder) Reboot(context.Context) error {
	if r.rebooted != nil {
		r.once.Do(func() { close(r.rebooted) })
	}

	return r.rebootErr
}

func (r *runtimeRecorder) RebootAvailable() bool      { return r.available || r.rebooted != nil }
func (*runtimeRecorder) ServiceAvailable(string) bool { return true }
func (r *runtimeRecorder) Restart(_ context.Context, service string) error {
	if r.restarted != nil {
		r.restarted <- service
	}

	return nil
}

func (*runtimeRecorder) Status(context.Context, string) (system.ServiceStatus, error) {
	return system.ServiceStatus{}, nil
}

func (failingConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (failingConn) Write([]byte) (int, error)        { return 0, errors.New("write failed") }
func (failingConn) Close() error                     { return nil }
func (failingConn) LocalAddr() net.Addr              { return nil }
func (failingConn) RemoteAddr() net.Addr             { return nil }
func (failingConn) SetDeadline(time.Time) error      { return nil }
func (failingConn) SetReadDeadline(time.Time) error  { return nil }
func (failingConn) SetWriteDeadline(time.Time) error { return nil }

type ringClipRecorder struct {
	path       string
	recordedAt time.Time
	err        error
}

func (r ringClipRecorder) Open(string) (*os.File, time.Time, error) {
	if r.err != nil {
		return nil, time.Time{}, r.err
	}

	file, err := os.Open(r.path) // #nosec G304 -- test path.

	return file, r.recordedAt, err
}

func (r ringClipRecorder) RecordedAt(string) time.Time { return r.recordedAt }

func TestServer_RingClip(t *testing.T) {
	server, _ := newTestServer(t)
	path := filepath.Join(t.TempDir(), "main.mp4")

	if err := os.WriteFile(path, []byte("mp4-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	server.SetRingClips(ringClipRecorder{path: path, recordedAt: time.Date(2026, 10, 26, 9, 30, 0, 0, time.UTC)})

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodGet, "/api/v3/entrypoints/main/clip/ring.mp4", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "video/mp4" || response.Body.String() != "mp4-bytes" {
		t.Fatalf("ring clip response = %d, headers = %#v, body = %q", response.Code, response.Header(), response.Body.String())
	}
}

func TestServer_RingClipNotFoundAndUnauthorized(t *testing.T) {
	server, _ := newTestServer(t)
	server.SetRingClips(ringClipRecorder{err: media.ErrRingClipNotFound})

	request := httptest.NewRequest(http.MethodGet, "/api/v3/entrypoints/main/clip/ring.mp4", nil)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated ring clip response = %d, want 401", response.Code)
	}

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request.Header.Set("Authorization", "Bearer "+token)

	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusNotFound {
		t.Fatalf("missing ring clip response = %d, want 404", response.Code)
	}
}

func TestServer_StateCarriesRingClipTime(t *testing.T) {
	server, store := newTestServer(t)
	server.SetRingClips(ringClipRecorder{recordedAt: time.Date(2026, 10, 26, 9, 30, 0, 123456789, time.UTC)})

	token, err := auth.NewStore(store).RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v3/state", nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	var body struct {
		State struct {
			Entrypoints []map[string]any `json:"entrypoints"`
		} `json:"state"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil || len(body.State.Entrypoints) != 1 {
		t.Fatalf("state response = %s", response.Body.String())
	}

	if got := body.State.Entrypoints[0]["ring_clip_recorded_at"]; got != "2026-10-26T09:30:00.123Z" {
		t.Fatalf("ring_clip_recorded_at = %#v, want 2026-10-26T09:30:00.123Z", got)
	}
}

type fakeGUIRinger struct {
	shown []bool
	muted bool
}

func (f *fakeGUIRinger) Next(_ context.Context, shown bool) bool {
	f.shown = append(f.shown, shown)
	return f.muted
}

func TestServer_GUIRinger(t *testing.T) {
	t.Parallel()

	get := func(server *Server, remoteAddr, query string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v3/gui/ringer"+query, nil)
		request.RemoteAddr = remoteAddr
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)

		return response
	}

	server, _ := newTestServer(t)

	if response := get(server, "127.0.0.1:5555", "?muted=1"); response.Code != http.StatusNotFound {
		t.Fatalf("without a hook = %d, want 404", response.Code)
	}

	ringer := &fakeGUIRinger{muted: false}
	server.SetGUIRinger(ringer)

	if response := get(server, "192.0.2.1:1234", "?muted=1"); response.Code != http.StatusNotFound {
		t.Fatalf("from the network = %d, want 404", response.Code)
	}

	if response := get(server, "127.0.0.1:5555", "?muted=yes"); response.Code != http.StatusBadRequest {
		t.Fatalf("invalid muted = %d, want 400", response.Code)
	}

	response := get(server, "127.0.0.1:5555", "?muted=1")
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != `{"muted":false}` {
		t.Fatalf("display request = %d %s, want 200 {\"muted\":false}", response.Code, response.Body.String())
	}

	if len(ringer.shown) != 1 || !ringer.shown[0] {
		t.Fatalf("shown = %v, want the display's muted", ringer.shown)
	}
}

type fakeWiFi struct {
	status wifi.Status
	ok     bool
	err    error
	sets   []bool
}

func (f *fakeWiFi) Status() (wifi.Status, bool) { return f.status, f.ok }

func (f *fakeWiFi) Set(enabled bool) error {
	if f.err != nil {
		return f.err
	}

	f.sets = append(f.sets, enabled)
	f.status.PowerSave = enabled
	f.status.Choice = wifi.ChoiceOff
	if enabled {
		f.status.Choice = wifi.ChoiceOn
	}

	return nil
}

func postWithToken(t *testing.T, server *Server, path string) *httptest.ResponseRecorder {
	t.Helper()

	token, err := server.auth.RotateBearer()
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, nil)
	request.Header.Set("Authorization", "Bearer "+token)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	return response
}

func TestServer_WiFiPowerSaveDisable(t *testing.T) {
	server, _ := newTestServer(t)
	control := &fakeWiFi{status: wifi.Status{Interface: "wlan0", PowerSave: true}, ok: true}
	server.SetWiFi(control)

	response := postWithToken(t, server, "/api/v3/system/wifi/power_save/disable")

	var body struct {
		State StateDTO `json:"state"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil {
		t.Fatalf("response = %d: %s", response.Code, response.Body.String())
	}

	if len(control.sets) != 1 || control.sets[0] {
		t.Fatalf("sets = %v, want [false]", control.sets)
	}

	got := body.State.SystemControl.WiFi
	if got == nil || got.PowerSave || got.Choice != wifi.ChoiceOff || got.Interface != "wlan0" {
		t.Fatalf("state wifi = %+v", got)
	}
}

func TestServer_WiFiPowerSaveWithoutInterface(t *testing.T) {
	server, _ := newTestServer(t)
	control := &fakeWiFi{}
	server.SetWiFi(control)

	response := postWithToken(t, server, "/api/v3/system/wifi/power_save/enable")
	if response.Code != http.StatusServiceUnavailable || len(control.sets) != 0 {
		t.Fatalf("response = %d, sets = %v", response.Code, control.sets)
	}

	if dto := server.currentPayload(); dto.SystemControl.WiFi != nil {
		t.Fatalf("state carries wifi without an interface: %+v", dto.SystemControl.WiFi)
	}
}

func TestServer_WiFiPowerSaveFailure(t *testing.T) {
	server, _ := newTestServer(t)
	server.SetWiFi(&fakeWiFi{status: wifi.Status{Interface: "wlan0"}, ok: true, err: errors.New("netlink errno 16")})

	response := postWithToken(t, server, "/api/v3/system/wifi/power_save/enable")
	if response.Code != http.StatusBadRequest || strings.Contains(response.Body.String(), "errno") {
		t.Fatalf("response = %d: %s", response.Code, response.Body.String())
	}
}
