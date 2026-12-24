package radius

import (
	"net"
	"testing"
)

func TestNormalizeCallingStationID(t *testing.T) {
	cases := map[string]string{
		"AA-BB-CC-DD-EE-FF":   "aa:bb:cc:dd:ee:ff",
		"aa:bb:cc:dd:ee:ff":   "aa:bb:cc:dd:ee:ff",
		"AABB.CCDD.EEFF":      "aa:bb:cc:dd:ee:ff",
		" 0050.56AB.cdef ":    "00:50:56:ab:cd:ef",
		"00-50-56-ab-cd-ef":   "00:50:56:ab:cd:ef",
		"185.12.34.56":        "185.12.34.56",
		"  Client-VPN-01  ":   "client-vpn-01",
		"":                    "",
	}
	for in, want := range cases {
		if got := NormalizeCallingStationID(in); got != want {
			t.Errorf("NormalizeCallingStationID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHealthProbeBuildAndVerify(t *testing.T) {
	secret := "CiscoISESecret!2026"
	nasIP := net.ParseIP("10.20.99.2")
	req, reqAuth, err := BuildHealthProbeRequest(42, secret, "ise-lb-healthcheck", "dummy-pass", nasIP)
	if err != nil {
		t.Fatalf("BuildHealthProbeRequest failed: %v", err)
	}

	meta, err := ParseMetadata(req)
	if err != nil {
		t.Fatalf("ParseMetadata failed: %v", err)
	}
	if meta.Code != CodeAccessRequest || meta.Identifier != 42 || meta.UserName != "ise-lb-healthcheck" {
		t.Fatalf("unexpected parsed metadata: %+v", meta)
	}
	if !meta.HasMessageAuth {
		t.Fatal("expected Message-Authenticator (Attr 80) to be present")
	}
	if err := VerifyRequestMessageAuthenticator(req, secret); err != nil {
		t.Fatalf("VerifyRequestMessageAuthenticator failed: %v", err)
	}
	if err := VerifyRequestMessageAuthenticator(req, "wrong-secret"); err == nil {
		t.Fatal("expected VerifyRequestMessageAuthenticator to fail with wrong secret")
	}

	// Verify both Access-Reject and Access-Accept pass health probe verification.
	for _, code := range []uint8{CodeAccessAccept, CodeAccessReject} {
		resp := BuildSignedResponse(code, 42, reqAuth, secret, "ISE-1")
		gotCode, err := VerifyHealthProbeResponse(resp, 42, reqAuth, secret)
		if err != nil {
			t.Fatalf("VerifyHealthProbeResponse failed for code %d: %v", code, err)
		}
		if gotCode != code {
			t.Fatalf("got code %d want %d", gotCode, code)
		}
	}

	// Wrong secret response must fail.
	badResp := BuildSignedResponse(CodeAccessReject, 42, reqAuth, "wrong-secret", "ISE-1")
	if _, err := VerifyHealthProbeResponse(badResp, 42, reqAuth, secret); err == nil {
		t.Fatal("expected VerifyHealthProbeResponse to reject bad authenticator")
	}
}

func TestExtractPersistenceKeyFallbackOrder(t *testing.T) {
	srcIP := net.ParseIP("10.50.0.5")

	k, kt := ExtractPersistenceKey(Metadata{CallingStationID: "0050.56AB.CDEF", UserName: "alice"}, srcIP)
	if k != "mac:00:50:56:ab:cd:ef" || kt != "calling-station-id" {
		t.Fatalf("unexpected key %q (%s)", k, kt)
	}

	k, kt = ExtractPersistenceKey(Metadata{UserName: "NetAdmin"}, srcIP)
	if k != "user:10.50.0.5|netadmin" || kt != "nas-user" {
		t.Fatalf("unexpected fallback key %q (%s)", k, kt)
	}

	k, kt = ExtractPersistenceKey(Metadata{}, srcIP)
	if k != "ip:10.50.0.5" || kt != "source-ip" {
		t.Fatalf("unexpected ip key %q (%s)", k, kt)
	}
}

func TestParseMetadataRejectsMalformed(t *testing.T) {
	if _, err := ParseMetadata([]byte{1, 2, 3}); err == nil {
		t.Fatal("expected error for short packet")
	}
	// Truncated attribute length
	bad := make([]byte, 24)
	bad[0] = CodeAccessRequest
	bad[3] = 24
	bad[20] = AttrCallingStationID
	bad[21] = 10 // claims 10 bytes, only 4 remain
	if _, err := ParseMetadata(bad); err == nil {
		t.Fatal("expected error for truncated attribute")
	}
}
