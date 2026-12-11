package gateway

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/nextlevelbuilder/goclaw/internal/providers"
)

// Fix round item 3: the v2 payload starts with a NUL tag, which the signer
// assumed cannot occur in a header value. DecodeBridgeHeaderValue can produce
// one (base64url sentinel), so a v2 payload could be re-split into the legacy
// 11-field "|" format and verify as a legacy signature. The middleware must
// reject decoded header values that contain control characters.

const bridgeSigV2TagForTest = "\x00goclaw-bridge-sig-v2"

func TestBridgeSecurity_V2PayloadResplitAsLegacy_Forbidden(t *testing.T) {
	legit := lineworksReq()
	sig := providers.SignBridgeFields(secGatewayToken, legit.fields())

	// The 13 length-prefixed tokens of the signed v2 payload.
	var tok []string
	for _, v := range []string{
		legit.agentID, legit.userID, legit.channel, legit.chatID, legit.peerKind, legit.workspace, legit.tenantID,
		legit.localKey, legit.sessionKey, legit.channelType, legit.senderID, "", "",
	} {
		tok = append(tok, strconv.Itoa(len(v))+":"+v)
	}
	// Re-split into the 11 legacy fields: agent carries the NUL tag, tenant
	// swallows four tokens (contains "|"), lk/sk/ct/sid take the last four.
	forged := bridgeReq{
		agentID:     providers.EncodeBridgeHeaderValue(bridgeSigV2TagForTest),
		userID:      tok[0],
		channel:     tok[1],
		chatID:      tok[2],
		peerKind:    tok[3],
		workspace:   tok[4],
		tenantID:    strings.Join(tok[5:9], "|"),
		localKey:    tok[9],
		sessionKey:  tok[10],
		channelType: tok[11],
		senderID:    tok[12],
	}
	code, seen := runMiddleware(t, forged, sig)
	if code != http.StatusForbidden || seen.called {
		t.Fatalf("re-split v2 payload accepted as legacy signature: status=%d called=%v", code, seen.called)
	}
}

func TestBridgeSecurity_ControlCharInDecodedHeader_Forbidden(t *testing.T) {
	for name, mutate := range map[string]func(*bridgeReq){
		"NUL in agent id":    func(b *bridgeReq) { b.agentID = providers.EncodeBridgeHeaderValue(b.agentID + "\x00") },
		"newline in chat id": func(b *bridgeReq) { b.chatID = providers.EncodeBridgeHeaderValue("g1\nx") },
		"DEL in sender id":   func(b *bridgeReq) { b.senderID = providers.EncodeBridgeHeaderValue("lineworks:a\x7f") },
		"NUL in workspace":   func(b *bridgeReq) { b.workspace = providers.EncodeBridgeHeaderValue("/ws\x00") },
		"tab in tenant id":   func(b *bridgeReq) { b.tenantID = providers.EncodeBridgeHeaderValue(b.tenantID + "\t") },
		"NUL in session key": func(b *bridgeReq) { b.sessionKey = providers.EncodeBridgeHeaderValue("sk\x00") },
		"NUL in delegation": func(b *bridgeReq) {
			b.delegationID = providers.EncodeBridgeHeaderValue("d\x00")
			b.delegationInputs = "/in"
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := lineworksReq()
			mutate(&b)
			// Even a signature that matches the decoded values must not pass.
			dec := bridgeReq{
				agentID: providers.DecodeBridgeHeaderValue(b.agentID), userID: b.userID, channel: b.channel,
				chatID: providers.DecodeBridgeHeaderValue(b.chatID), peerKind: b.peerKind,
				workspace: providers.DecodeBridgeHeaderValue(b.workspace), tenantID: providers.DecodeBridgeHeaderValue(b.tenantID),
				localKey: b.localKey, sessionKey: providers.DecodeBridgeHeaderValue(b.sessionKey),
				channelType: b.channelType, senderID: providers.DecodeBridgeHeaderValue(b.senderID),
				delegationID: providers.DecodeBridgeHeaderValue(b.delegationID), delegationInputs: b.delegationInputs,
			}
			sig := providers.SignBridgeFields(secGatewayToken, dec.fields())
			var called bool
			mw := bridgeContextMiddleware(secGatewayToken, &stubAgentKeyStore{}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, b.request(sig, nil))
			if rec.Code != http.StatusForbidden || called {
				t.Fatalf("status=%d called=%v, want 403", rec.Code, called)
			}
			if !strings.Contains(rec.Body.String(), "control character") {
				t.Fatalf("403 body = %q, want an explicit control-character reason", rec.Body.String())
			}
		})
	}
}

// Control: CJK (encoded, no control characters) still passes.
func TestBridgeSecurity_NonASCIIHeaderStillAccepted(t *testing.T) {
	b := lineworksReq()
	b.chatID = providers.EncodeBridgeHeaderValue("群組一")
	f := b.fields()
	f.ChatID = "群組一"
	code, seen := runMiddleware(t, b, providers.SignBridgeFields(secGatewayToken, f))
	if code != http.StatusOK || !seen.called {
		t.Fatalf("non-ASCII header rejected: status=%d called=%v", code, seen.called)
	}
	_ = uuid.Nil
}
