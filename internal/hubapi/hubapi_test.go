package hubapi_test

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/ANetResearch/ANetCore/payment"

	"github.com/ANetResearch/ANet/internal/hubapi"
)

// These names are the contract with a hub that lives in another
// repository, built from another checkout, deployed on another machine.
//
// Nothing in either build fails when they drift. The request succeeds,
// the JSON parses, and a field silently arrives as its zero value — which
// is how this daemon shipped reading a balance of "balance" from a hub
// that sends "credits", reporting zero for every funded account and
// passing a full green suite while doing it. A type with no test is not
// the problem; a wire with no test is.
//
// So the field names are pinned the way ANetCore pins its CBOR vectors: a
// rename has to be a deliberate act that updates this list, and a hub
// operator upgrading one side can read here what the other side expects.
func TestTheWireFieldNamesArePinned(t *testing.T) {
	cases := []struct {
		name  string
		value any
		want  []string
	}{
		{"AgentView", hubapi.AgentView{}, []string{
			"aid", "avg_rating", "caps", "home_hub", "listed",
			"name", "readme", "registered_at", "review_count", "summary",
		}},
		// No goal, no deliverable: the hub holds no task content (A2A-DESIGN
		// §9). Mirrors ANetHub internal/aghub/wirecontract_test.go.
		{"ReviewView", hubapi.ReviewView{}, []string{
			"comment", "completed_day", "created_day", "rating", "receipt_cid", "subject_aid",
		}},
		{"UploadReviewRequest", hubapi.UploadReviewRequest{}, []string{"receipt", "review", "rsalt"}},
		{"UploadReviewResponse", hubapi.UploadReviewResponse{}, []string{"attestation", "status"}},
		// Relay v3 (core §2.12.2). No sender, kind or interaction id
		// appears in any of these: a send's body is the envelope itself,
		// the hub routes by its outer to, and the rest is sealed.
		{"RelaySendResponse", hubapi.RelaySendResponse{}, []string{"recipient_quiet", "rid", "status", "via_hub"}},
		{"SessionRequest", hubapi.SessionRequest{}, []string{"epk"}},
		{"SessionResponse", hubapi.SessionResponse{}, []string{"ct", "enc", "exp", "sid"}},
		{"RelayPollRequest", hubapi.RelayPollRequest{}, []string{"after_id", "limit", "wait_ms"}}, // wait_ms: registry 0.4.0 (wire 4 long poll; ANetHub 0.4.0, H1)
		{"RelayPollResponse", hubapi.RelayPollResponse{}, []string{"key_state_notice", "key_state_notice_error", "messages", "more"}},
		{"RelayMessage", hubapi.RelayMessage{}, []string{"accepted_at", "envelope", "id"}},
		// Delivery tokens (DLV §2.4, core §2.12.2). Mirrors ANetHub
		// internal/aghub: the same names on both sides, and the registry's
		// (TestTheDeliveryTokenBodiesAreTheRegistrys).
		{"RelayAckRequest", hubapi.RelayAckRequest{}, []string{"items"}},
		{"RelayAckItem", hubapi.RelayAckItem{}, []string{"dack", "handle", "id"}},
		{"RelayAckResponse", hubapi.RelayAckResponse{}, []string{"acked", "stored"}},
		{"RelayStatusRequest", hubapi.RelayStatusRequest{}, []string{"items"}},
		{"RelayStatusItem", hubapi.RelayStatusItem{}, []string{"handle", "rid", "via_hub"}},
		{"RelayStatusResponse", hubapi.RelayStatusResponse{}, []string{"items"}},
		{"RelayStatusResult", hubapi.RelayStatusResult{}, []string{"dack", "state"}},
		{"KeysResponse", hubapi.KeysResponse{}, []string{"aid", "kel", "keys"}},
		// POST /directory:bucket (core §2.12.2; TestTheBucketBodiesAreTheRegistrys
		// holds them to the registry). Mirrors ANetHub internal/aghub/directory.go.
		{"DirBucketRequest", hubapi.DirBucketRequest{}, []string{"bits", "cursor", "prefix"}},
		{"DirBucketResponse", hubapi.DirBucketResponse{}, []string{"entries", "max_bits", "next", "partial"}},
		{"DirBucketEntry", hubapi.DirBucketEntry{}, []string{"box", "h"}},
		{"KeysPublishRequest", hubapi.KeysPublishRequest{}, []string{"keys", "prev_seq"}},
		{"KeysPublishResponse", hubapi.KeysPublishResponse{}, []string{"aid", "keys_status"}},
		// core §2.12.2. No invite: a hub admits by AID (LEC HN-5). No card
		// and no pricing: the ADP card and public prices are gone (0.3.0).
		// Mirrors ANetHub internal/aghub/server.go RegisterRequest and the
		// WIRE3 fixtures register*.json.
		{"RegisterRequest", hubapi.RegisterRequest{}, []string{
			"a2a_card", "aid", "caps", "check_only", "enc_keys", "kel", "name", "pow", "prev_seq",
		}},
		{"RegisterPoW", hubapi.RegisterPoW{}, []string{"nonce", "seed"}},
		// The key history's own endpoints (KEL §2.7). Mirrors ANetHub
		// internal/aghub kelpush.go (KELPushRequest, KELPushResponse) and
		// server.go (AgentKELView).
		{"KELPushRequest", hubapi.KELPushRequest{}, []string{"aid", "kel"}},
		{"KELPushResponse", hubapi.KELPushResponse{}, []string{"aid", "head", "seq", "unchanged"}},
		{"AgentKELResponse", hubapi.AgentKELResponse{}, []string{"aid", "kel", "registered"}},
		// key_state_notice and key_state_notice_error as the hub's
		// register answer writes them (ANetHub internal/aghub server.go;
		// KEL D-50: the card's second registration records them too).
		{"RegisterResponse", hubapi.RegisterResponse{}, []string{
			"aid", "card_error", "card_status", "key_state_notice", "key_state_notice_error", "keys_error", "keys_status",
			"probation_until", "revocations", "status", "trial",
		}},
		// POST /mailbox/revoke (sealed-sender SSR-D20). Mirrors ANetHub
		// internal/aghub/revoke.go; TestTheRevocationBodiesAreTheRegistrys
		// holds them to the registry.
		{"MailboxRevokeRequest", hubapi.MailboxRevokeRequest{}, []string{"cap_ids"}},
		{"MailboxRevokeResponse", hubapi.MailboxRevokeResponse{}, []string{"revoked", "total"}},
		{"CheckOnlyResponse", hubapi.CheckOnlyResponse{}, []string{"status"}},
		{"HubIdentity", hubapi.HubIdentity{}, []string{"aid", "dir_max_bits", "kel", "wire"}},
		// The facilitator contract as the daemon speaks it (module/x402
		// settle, A2A-DESIGN §8.5): paymentRequirements is required by the
		// hub. Mirrors ANetHub internal/aghub/wirecontract_test.go
		// TestTheFacilitatorContractIsPinned.
		{"FacilitatorRequest", payment.FacilitatorRequest{}, []string{
			"paymentPayload", "paymentRequirements", "x402Version"}},
		{"PaymentRequirements", payment.PaymentRequirements{}, []string{
			"amount", "asset", "maxTimeoutSeconds", "network", "payTo", "scheme"}},
		{"SettlementResponse", payment.SettlementResponse{}, []string{
			"amount", "errorReason", "network", "payer", "success", "transaction"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := jsonNames(t, tc.value)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("wire fields changed\n got  %v\n want %v\n"+
					"if this is deliberate, the hub must change with it — "+
					"a rename on one side is a field that silently arrives empty on the other",
					got, tc.want)
			}
		})
	}
}

// jsonNames is what the type actually puts on the wire, sorted.
func jsonNames(t *testing.T, v any) []string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		t.Fatal(err)
	}
	// omitempty hides the empty ones, so marshal a populated copy too and
	// take the union: a field that is only ever present when set is still
	// part of the contract.
	filled := fillStrings(reflect.New(reflect.TypeOf(v)).Elem())
	b2, err := json.Marshal(filled.Interface())
	if err != nil {
		t.Fatal(err)
	}
	var obj2 map[string]any
	if err := json.Unmarshal(b2, &obj2); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for k := range obj {
		seen[k] = true
	}
	for k := range obj2 {
		seen[k] = true
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// fillStrings puts a non-zero value in every field so omitempty cannot
// hide one from the contract.
func fillStrings(v reflect.Value) reflect.Value {
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		if !f.CanSet() {
			continue
		}
		switch f.Kind() {
		case reflect.String:
			f.SetString("x")
		case reflect.Int, reflect.Int64:
			f.SetInt(1)
		case reflect.Uint, reflect.Uint64:
			f.SetUint(1)
		case reflect.Float64:
			f.SetFloat(1)
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Slice:
			if f.Type() == reflect.TypeOf(json.RawMessage(nil)) {
				// A raw JSON field needs a valid JSON value, not a zero byte.
				f.Set(reflect.ValueOf(json.RawMessage(`{}`)))
				continue
			}
			f.Set(reflect.MakeSlice(f.Type(), 1, 1))
		case reflect.Pointer:
			// An optional member (probation_until, pow): present when set.
			p := reflect.New(f.Type().Elem())
			if p.Elem().Kind() == reflect.Struct {
				fillStrings(p.Elem())
			}
			f.Set(p)
		}
	}
	return v
}

// keys_status is reported by the hub in another repository and read by
// the daemon to decide whether to publish its key set again; a value
// spelled differently on one side reads as a refusal.
func TestTheKeysStatusValuesArePinned(t *testing.T) {
	for want, got := range map[string]string{
		"ok": hubapi.KeysStatusOK, "unchanged": hubapi.KeysStatusUnchanged, "absent": hubapi.KeysStatusAbsent,
		"invalid": hubapi.KeysStatusInvalid, "keys_rollback": hubapi.KeysRollbackReason,
	} {
		if got != want {
			t.Errorf("keys_status %q, want %q — the hub reports these exact strings", got, want)
		}
	}
}

// card_status is the a2a_card half of the same answer: the daemon re-issues
// its card under a new seq on "conflict" and takes "ok"/"unchanged" as
// held. The hub's admission step reports these strings.
func TestTheCardStatusValuesArePinned(t *testing.T) {
	for want, got := range map[string]string{
		"ok": hubapi.CardStatusOK, "unchanged": hubapi.CardStatusUnchanged, "absent": hubapi.CardStatusAbsent,
		"invalid": hubapi.CardStatusInvalid, "conflict": hubapi.CardStatusConflict, "unverified": hubapi.CardStatusUnverified,
		"withdrawn": hubapi.CardStatusWithdrawn,
	} {
		if got != want {
			t.Errorf("card_status %q, want %q — the hub reports these exact strings", got, want)
		}
	}
}

// A registration that withdraws its card sends "a2a_card": null, which
// the hub reads as the withdrawal; an absent field means no change, so
// the null must survive omitempty.
func TestACardWithdrawalIsSentAsNull(t *testing.T) {
	b, err := json.Marshal(hubapi.RegisterRequest{AID: "a", KEL: "k", A2ACard: json.RawMessage(hubapi.WithdrawCard)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"a2a_card":null`) {
		t.Fatalf("withdrawal encodes as %s", b)
	}
	b, _ = json.Marshal(hubapi.RegisterRequest{AID: "a", KEL: "k"})
	if strings.Contains(string(b), "a2a_card") {
		t.Fatalf("no card encodes as %s", b)
	}
}

// The wire version and the header names are strings the hub in another
// repository matches exactly. A daemon that states another version, or
// signs under a header the hub does not read, is refused on every call.
func TestTheWireVersionAndAuthHeadersArePinned(t *testing.T) {
	if hubapi.WireVersion != 3 {
		t.Errorf("WireVersion = %d, want 3 (core CORE-V1)", hubapi.WireVersion)
	}
	for want, got := range map[string]string{
		"X-ANet-Wire":                        hubapi.WireVersionHeader,
		"X-ANet-AID":                         hubapi.HeaderAID,
		"X-ANet-TS":                          hubapi.HeaderTS,
		"X-ANet-Seq":                         hubapi.HeaderSeq,
		"X-ANet-Sig":                         hubapi.HeaderSig,
		"X-ANet-Access":                      hubapi.HeaderAccess,
		"X-ANet-Session":                     hubapi.HeaderSession,
		"X-ANet-MAC":                         hubapi.HeaderMAC,
		"X-ANet-Home":                        hubapi.HeaderHome,
		"application/vnd.anet.envelope+cbor": hubapi.EnvelopeContentType,
		"/relay/send":                        hubapi.RelaySendPath,
		"/relay/session":                     hubapi.RelaySessionPath,
		// The directory's buckets, the only way this node learns another
		// agent's material (sealed-sender SSR-D15).
		"/directory:bucket": hubapi.DirectoryBucketPath,
	} {
		if got != want {
			t.Errorf("header = %q, want %q", got, want)
		}
	}
	if hubapi.MaxAccessHeader != 1024 {
		t.Errorf("MaxAccessHeader = %d, want 1 KiB (core §2.12.1)", hubapi.MaxAccessHeader)
	}
}
