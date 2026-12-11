package providers

import (
	"strconv"
	"testing"
)

// Spec: gateway-bridge-security > Single unambiguous bridge signature and
// Untrusted headers not used without verification (design D5).
//
// A signature produced for one combination of fields MUST NOT verify as a
// different combination; sender/channelType are trusted only when the new-format
// signature covers them.

const sigTestKey = "gateway-token"

func sigBase() BridgeSigFields {
	return BridgeSigFields{
		AgentID: "11111111-1111-1111-1111-111111111111", UserID: "u1", Channel: "lw-main",
		ChatID: "chat1", PeerKind: "group", Workspace: "/ws", TenantID: "tenant-1",
		LocalKey: "lk", SessionKey: "sk",
		ChannelType: "lineworks", SenderID: "lineworks:42",
	}
}

func sigWithDelegation() BridgeSigFields {
	f := sigBase()
	f.DelegationID = "deleg-1"
	f.DelegationInputs = "/runtime/inputs"
	return f
}

// legacySig signs in the pre-upgrade formats (SignBridgeContext with extras).
func legacySig(f BridgeSigFields, extra ...string) string {
	return SignBridgeContext(sigTestKey, f.AgentID, f.UserID, f.Channel, f.ChatID, f.PeerKind, f.Workspace, f.TenantID, extra...)
}

func TestVerifyBridgeFields_Table(t *testing.T) {
	base := sigBase()
	deleg := sigWithDelegation()

	// Request-side field sets the attacker/relay may present.
	senderReplay := base // delegation headers absent, sender headers carry the delegation values
	senderReplay.ChannelType = deleg.DelegationID
	senderReplay.SenderID = deleg.DelegationInputs

	tests := []struct {
		name       string
		fields     BridgeSigFields
		sig        string
		wantOK     bool
		wantTenant bool
		wantSender bool
	}{
		{
			name:   "new format, no delegation: everything verified",
			fields: base, sig: SignBridgeFields(sigTestKey, base),
			wantOK: true, wantTenant: true, wantSender: true,
		},
		{
			name:   "new format with delegation: accepted; sender NOT marked verified (fail closed)",
			fields: deleg, sig: SignBridgeFields(sigTestKey, deleg),
			wantOK: true, wantTenant: true, wantSender: false,
		},
		{
			name:   "old custom sender format (4 extras): accepted, sender unverified",
			fields: base, sig: legacySig(base, base.LocalKey, base.SessionKey, base.ChannelType, base.SenderID),
			wantOK: true, wantTenant: true, wantSender: false,
		},
		{
			name:   "old localKey+sessionKey format: accepted, sender unverified",
			fields: base, sig: legacySig(base, base.LocalKey, base.SessionKey),
			wantOK: true, wantTenant: true, wantSender: false,
		},
		{
			name:   "old format without extras: accepted, sender unverified",
			fields: base, sig: legacySig(base),
			wantOK: true, wantTenant: true, wantSender: false,
		},
		{
			name:   "old format without tenant: accepted, tenant and sender unverified",
			fields: base, sig: SignBridgeContext(sigTestKey, base.AgentID, base.UserID, base.Channel, base.ChatID, base.PeerKind, base.Workspace, ""),
			wantOK: true, wantTenant: false, wantSender: false,
		},
		{
			// Old upstream delegation signature replayed as a sender signature:
			// the delegation values ride in X-Channel-Type / X-Sender-ID, no delegation headers.
			name:   "old upstream delegation signature replayed as sender signature: sender unverified",
			fields: senderReplay, sig: legacySig(deleg, deleg.LocalKey, deleg.SessionKey, deleg.DelegationID, deleg.DelegationInputs),
			wantOK: true, wantTenant: true, wantSender: false,
		},
		{
			name:   "old upstream delegation signature with delegation headers: rejected (no fallback tier)",
			fields: deleg, sig: legacySig(deleg, deleg.LocalKey, deleg.SessionKey, deleg.DelegationID, deleg.DelegationInputs),
			wantOK: false,
		},
		{
			name:   "old custom sender signature with delegation headers: rejected",
			fields: deleg, sig: legacySig(base, base.LocalKey, base.SessionKey, base.ChannelType, base.SenderID),
			wantOK: false,
		},
		{
			name:   "new delegation signature with the delegation headers removed: rejected",
			fields: base, sig: SignBridgeFields(sigTestKey, deleg),
			wantOK: false,
		},
		{
			name:   "new sender signature with delegation headers added: rejected",
			fields: deleg, sig: SignBridgeFields(sigTestKey, base),
			wantOK: false,
		},
		{
			name:   "only delegation id present: rejected",
			fields: func() BridgeSigFields { f := base; f.DelegationID = "deleg-1"; return f }(),
			sig:    SignBridgeFields(sigTestKey, func() BridgeSigFields { f := base; f.DelegationID = "deleg-1"; return f }()),
			wantOK: false,
		},
		{
			name:   "only delegation inputs present: rejected",
			fields: func() BridgeSigFields { f := base; f.DelegationInputs = "/in"; return f }(),
			sig:    SignBridgeFields(sigTestKey, func() BridgeSigFields { f := base; f.DelegationInputs = "/in"; return f }()),
			wantOK: false,
		},
		{
			name: "forged sender header under a new-format signature: rejected",
			fields: func() BridgeSigFields {
				f := base
				f.SenderID = "lineworks:99"
				return f
			}(),
			sig:    SignBridgeFields(sigTestKey, base),
			wantOK: false,
		},
		{
			name: "forged channelType header under a new-format signature: rejected",
			fields: func() BridgeSigFields {
				f := base
				f.ChannelType = "telegram"
				return f
			}(),
			sig:    SignBridgeFields(sigTestKey, base),
			wantOK: false,
		},
		{
			name:   "wrong key: rejected",
			fields: base, sig: SignBridgeFields("other-key", base),
			wantOK: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := VerifyBridgeFields(sigTestKey, tc.fields, tc.sig)
			if got.OK != tc.wantOK {
				t.Fatalf("OK = %v, want %v", got.OK, tc.wantOK)
			}
			if !tc.wantOK {
				if got.TenantVerified || got.SenderVerified {
					t.Fatalf("rejected request must not report verification: %+v", got)
				}
				return
			}
			if got.TenantVerified != tc.wantTenant {
				t.Errorf("TenantVerified = %v, want %v", got.TenantVerified, tc.wantTenant)
			}
			if got.SenderVerified != tc.wantSender {
				t.Errorf("SenderVerified = %v, want %v", got.SenderVerified, tc.wantSender)
			}
		})
	}
}

// A field value containing the separator must not let one field set collide with
// another (adjacent fields shifting across a "|").
func TestSignBridgeFields_SeparatorInsideFieldDoesNotCollide(t *testing.T) {
	a := sigBase()
	a.Channel, a.ChatID = "a|b", ""
	b := sigBase()
	b.Channel, b.ChatID = "a", "b|"
	if SignBridgeFields(sigTestKey, a) == SignBridgeFields(sigTestKey, b) {
		t.Fatal("different field sets produced the same signature (separator ambiguity)")
	}
	if got := VerifyBridgeFields(sigTestKey, b, SignBridgeFields(sigTestKey, a)); got.OK {
		t.Fatal("signature for one field set verified as a different one")
	}
}

// Empty placeholders keep positions distinct: channelType="x" must not equal senderID="x".
func TestSignBridgeFields_PositionsAreDistinct(t *testing.T) {
	a := sigBase()
	a.ChannelType, a.SenderID = "x", ""
	b := sigBase()
	b.ChannelType, b.SenderID = "", "x"
	if SignBridgeFields(sigTestKey, a) == SignBridgeFields(sigTestKey, b) {
		t.Fatal("channelType and senderID are interchangeable in the signature")
	}
	c := sigBase()
	c.SenderID, c.DelegationID, c.DelegationInputs = "x", "", ""
	d := sigBase()
	d.SenderID, d.DelegationID, d.DelegationInputs = "", "x", "y"
	if SignBridgeFields(sigTestKey, c) == SignBridgeFields(sigTestKey, d) {
		t.Fatal("sender fields and delegation fields are interchangeable in the signature")
	}
}

// A new-format signature must not verify as an old-format one: a signature
// computed over the new payload cannot be accepted by any legacy tier.
func TestSignBridgeFields_DiffersFromEveryLegacyFormat(t *testing.T) {
	f := sigBase()
	got := SignBridgeFields(sigTestKey, f)
	for name, legacy := range map[string]string{
		"4 extras":  legacySig(f, f.LocalKey, f.SessionKey, f.ChannelType, f.SenderID),
		"2 extras":  legacySig(f, f.LocalKey, f.SessionKey),
		"no extras": legacySig(f),
	} {
		if got == legacy {
			t.Errorf("new-format signature equals the legacy %s signature (no domain separation)", name)
		}
	}
}

// The version tag is the domain separator between the new and the legacy
// payload shapes. Without it, a legacy signature over fields chosen so that the
// "|"-joined legacy payload equals the new "|<len>:<value>" payload would verify
// as a new-format signature. Build exactly that legacy signature and require it
// to differ from the new one.
func TestSignBridgeFields_VersionTagSeparatesFromCraftedLegacyPayload(t *testing.T) {
	f := sigBase()
	vals := []string{
		f.AgentID, f.UserID, f.Channel, f.ChatID, f.PeerKind, f.Workspace, f.TenantID,
		f.LocalKey, f.SessionKey, f.ChannelType, f.SenderID, f.DelegationID, f.DelegationInputs,
	}
	segs := make([]string, len(vals))
	for i, v := range vals {
		segs[i] = strconv.Itoa(len(v)) + ":" + v
	}
	// legacy payload = a0|a1|...|a13 with a0 == "" reproduces "|seg0|seg1|...".
	crafted := SignBridgeContext(sigTestKey, "", segs[0], segs[1], segs[2], segs[3], segs[4], segs[5], segs[6:]...)
	if SignBridgeFields(sigTestKey, f) == crafted {
		t.Fatal("a crafted legacy-payload signature equals the new-format signature (version tag missing: no domain separation)")
	}
}
