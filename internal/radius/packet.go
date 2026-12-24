package radius

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
)

const (
	CodeAccessRequest      uint8 = 1
	CodeAccessAccept       uint8 = 2
	CodeAccessReject       uint8 = 3
	CodeAccountingRequest  uint8 = 4
	CodeAccountingResponse uint8 = 5
	CodeAccessChallenge    uint8 = 11
	CodeStatusServer       uint8 = 12
)

const (
	AttrUserName             uint8 = 1
	AttrUserPassword         uint8 = 2
	AttrNASIPAddress         uint8 = 4
	AttrReplyMessage         uint8 = 18
	AttrState                uint8 = 24
	AttrCallingStationID     uint8 = 31
	AttrMessageAuthenticator uint8 = 80
)

const (
	MinPacketLen = 20
	MaxPacketLen = 4096
)

type Metadata struct {
	Code                uint8
	Identifier          uint8
	Length              uint16
	Authenticator       [16]byte
	UserName            string
	CallingStationID    string
	NASIP               net.IP
	HasMessageAuth      bool
	MessageAuthOffset   int
	MessageAuthValue    [16]byte
	ReplyMessage        string
}

// ParseMetadata safely parses RFC 2865 header & key attributes without panicking on malformed frames.
func ParseMetadata(raw []byte) (Metadata, error) {
	var m Metadata
	if len(raw) < MinPacketLen {
		return m, fmt.Errorf("radius packet too short: %d bytes", len(raw))
	}
	hdrLen := binary.BigEndian.Uint16(raw[2:4])
	if int(hdrLen) < MinPacketLen || int(hdrLen) > len(raw) || int(hdrLen) > MaxPacketLen {
		return m, fmt.Errorf("invalid radius length header %d (actual %d)", hdrLen, len(raw))
	}

	m.Code = raw[0]
	m.Identifier = raw[1]
	m.Length = hdrLen
	copy(m.Authenticator[:], raw[4:20])

	pos := MinPacketLen
	end := int(hdrLen)
	for pos < end {
		if pos+2 > end {
			return m, fmt.Errorf("truncated attribute header at offset %d", pos)
		}
		attrType := raw[pos]
		attrLen := int(raw[pos+1])
		if attrLen < 2 || pos+attrLen > end {
			return m, fmt.Errorf("invalid attribute len %d for type %d at offset %d", attrLen, attrType, pos)
		}
		val := raw[pos+2 : pos+attrLen]
		switch attrType {
		case AttrUserName:
			if m.UserName == "" {
				m.UserName = string(val)
			}
		case AttrCallingStationID:
			if m.CallingStationID == "" {
				m.CallingStationID = string(val)
			}
		case AttrNASIPAddress:
			if len(val) == 4 && m.NASIP == nil {
				ip := make(net.IP, 4)
				copy(ip, val)
				m.NASIP = ip
			}
		case AttrReplyMessage:
			if m.ReplyMessage == "" {
				m.ReplyMessage = string(val)
			}
		case AttrMessageAuthenticator:
			if len(val) == 16 {
				m.HasMessageAuth = true
				m.MessageAuthOffset = pos + 2
				copy(m.MessageAuthValue[:], val)
			}
		}
		pos += attrLen
	}
	return m, nil
}

// NormalizeCallingStationID canonicalizes Cisco/WLC MAC formats (AA-BB-CC-DD-EE-FF,
// aabb.ccdd.eeff, aa:bb:cc:dd:ee:ff) into lowercase aa:bb:cc:dd:ee:ff.
// Non-MAC identifiers (such as VPN client IP or phone ID) are trimmed and lowercased.
func NormalizeCallingStationID(val string) string {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return ""
	}
	var hexOnly strings.Builder
	hexOnly.Grow(len(trimmed))
	onlyMacChars := true
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		switch {
		case c >= '0' && c <= '9':
			hexOnly.WriteByte(c)
		case c >= 'a' && c <= 'f':
			hexOnly.WriteByte(c)
		case c >= 'A' && c <= 'F':
			hexOnly.WriteByte(c + ('a' - 'A'))
		case c == ':' || c == '-' || c == '.':
			// valid MAC separator
		default:
			onlyMacChars = false
		}
	}
	if onlyMacChars && hexOnly.Len() == 12 {
		h := hexOnly.String()
		return h[0:2] + ":" + h[2:4] + ":" + h[4:6] + ":" + h[6:8] + ":" + h[8:10] + ":" + h[10:12]
	}
	return strings.ToLower(trimmed)
}

// NormalizeSearchTerm normalizes partial or full Cisco MAC notation in search queries.
func NormalizeSearchTerm(q string) string {
	q = strings.TrimSpace(q)
	if q == "" {
		return ""
	}
	// If it looks like full MAC, return canonical xx:xx:xx:xx:xx:xx.
	norm := NormalizeCallingStationID(q)
	return norm
}

// ExtractPersistenceKey chooses the strongest persistence key for Cisco ISE RADIUS traffic:
// 1. Normalized Calling-Station-Id (Attribute 31 - MAC / client endpoint ID)
// 2. NAS/Source IP + User-Name (fallback when Attribute 31 is absent, e.g. RADIUS CLI login)
// 3. Packet Source IP
func ExtractPersistenceKey(meta Metadata, srcIP net.IP) (key string, keyType string) {
	if cs := NormalizeCallingStationID(meta.CallingStationID); cs != "" {
		return "mac:" + cs, "calling-station-id"
	}
	ipStr := "unknown"
	if srcIP != nil {
		ipStr = srcIP.String()
	}
	if u := strings.TrimSpace(meta.UserName); u != "" {
		return "user:" + ipStr + "|" + strings.ToLower(u), "nas-user"
	}
	return "ip:" + ipStr, "source-ip"
}

// EncryptUserPassword applies RFC 2865 Section 5.2 MD5 XOR obfuscation.
func EncryptUserPassword(password, secret string, reqAuth [16]byte) []byte {
	pw := []byte(password)
	paddedLen := len(pw)
	if paddedLen == 0 {
		paddedLen = 16
	} else if rem := paddedLen % 16; rem != 0 {
		paddedLen += 16 - rem
	}
	padded := make([]byte, paddedLen)
	copy(padded, pw)

	out := make([]byte, paddedLen)
	prev := reqAuth[:]
	for i := 0; i < paddedLen; i += 16 {
		h := md5.New()
		h.Write([]byte(secret))
		h.Write(prev)
		b := h.Sum(nil)
		for j := 0; j < 16; j++ {
			out[i+j] = padded[i+j] ^ b[j]
		}
		prev = out[i : i+16]
	}
	return out
}

// BuildHealthProbeRequest builds a Cisco ISE BLAST-RADIUS (CVE-2024-3596) compliant
// Access-Request containing User-Name, encrypted User-Password, optional NAS-IP-Address,
// and RFC 3579 Message-Authenticator (Attribute 80, HMAC-MD5).
func BuildHealthProbeRequest(id uint8, secret, username, password string, nasIP net.IP) ([]byte, [16]byte, error) {
	var reqAuth [16]byte
	if _, err := rand.Read(reqAuth[:]); err != nil {
		return nil, reqAuth, fmt.Errorf("generate request authenticator: %w", err)
	}
	return BuildAccessRequest(id, reqAuth, secret, username, password, "", nasIP)
}

// BuildAccessRequest builds a signed Access-Request with optional Calling-Station-Id and NAS-IP.
func BuildAccessRequest(id uint8, reqAuth [16]byte, secret, username, password, callingStationID string, nasIP net.IP) ([]byte, [16]byte, error) {
	attrs := make([]byte, 0, 128)
	if username != "" {
		attrs = appendAttr(attrs, AttrUserName, []byte(username))
	}
	if password != "" {
		encPw := EncryptUserPassword(password, secret, reqAuth)
		attrs = appendAttr(attrs, AttrUserPassword, encPw)
	}
	if callingStationID != "" {
		attrs = appendAttr(attrs, AttrCallingStationID, []byte(callingStationID))
	}
	if ip4 := nasIP.To4(); ip4 != nil {
		attrs = appendAttr(attrs, AttrNASIPAddress, ip4)
	}

	// Reserve Attribute 80 (Message-Authenticator): 1 byte type + 1 byte len (18) + 16 zero bytes.
	msgAuthValOffset := MinPacketLen + len(attrs) + 2
	attrs = appendAttr(attrs, AttrMessageAuthenticator, make([]byte, 16))

	totalLen := MinPacketLen + len(attrs)
	if totalLen > MaxPacketLen {
		return nil, reqAuth, fmt.Errorf("radius packet length %d exceeds max", totalLen)
	}

	pkt := make([]byte, totalLen)
	pkt[0] = CodeAccessRequest
	pkt[1] = id
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	copy(pkt[4:20], reqAuth[:])
	copy(pkt[20:], attrs)

	mac := hmac.New(md5.New, []byte(secret))
	mac.Write(pkt)
	copy(pkt[msgAuthValOffset:msgAuthValOffset+16], mac.Sum(nil))

	return pkt, reqAuth, nil
}

// BuildAccountingRequest builds a valid RFC 2866 Accounting-Request signed with Request Authenticator.
func BuildAccountingRequest(id uint8, secret, username, callingStationID string, nasIP net.IP) ([]byte, [16]byte, error) {
	var reqAuth [16]byte
	attrs := make([]byte, 0, 96)
	if username != "" {
		attrs = appendAttr(attrs, AttrUserName, []byte(username))
	}
	if callingStationID != "" {
		attrs = appendAttr(attrs, AttrCallingStationID, []byte(callingStationID))
	}
	if ip4 := nasIP.To4(); ip4 != nil {
		attrs = appendAttr(attrs, AttrNASIPAddress, ip4)
	}
	totalLen := MinPacketLen + len(attrs)
	pkt := make([]byte, totalLen)
	pkt[0] = CodeAccountingRequest
	pkt[1] = id
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	copy(pkt[20:], attrs)

	// RFC 2866 Request Authenticator = MD5(Code + ID + Length + 16 zero octets + Attributes + Secret)
	h := md5.New()
	h.Write(pkt)
	h.Write([]byte(secret))
	copy(reqAuth[:], h.Sum(nil))
	copy(pkt[4:20], reqAuth[:])
	return pkt, reqAuth, nil
}

// VerifyRequestMessageAuthenticator checks RFC 3579 Attribute 80 HMAC-MD5 on an Access-Request.
func VerifyRequestMessageAuthenticator(raw []byte, secret string) error {
	meta, err := ParseMetadata(raw)
	if err != nil {
		return err
	}
	if !meta.HasMessageAuth {
		return errors.New("missing Message-Authenticator attribute (80)")
	}
	buf := make([]byte, meta.Length)
	copy(buf, raw[:meta.Length])
	for i := 0; i < 16; i++ {
		buf[meta.MessageAuthOffset+i] = 0
	}
	mac := hmac.New(md5.New, []byte(secret))
	mac.Write(buf)
	expected := mac.Sum(nil)
	if !hmac.Equal(expected, meta.MessageAuthValue[:]) {
		return errors.New("Message-Authenticator HMAC-MD5 mismatch")
	}
	return nil
}

// BuildSignedResponse constructs an authentic RFC 2865/2866 RADIUS response packet
// (including Message-Authenticator for Access-Accept/Reject/Challenge).
func BuildSignedResponse(code, id uint8, reqAuth [16]byte, secret, replyMessage string) []byte {
	attrs := make([]byte, 0, 96)
	if replyMessage != "" {
		attrs = appendAttr(attrs, AttrReplyMessage, []byte(replyMessage))
	}
	includeMsgAuth := code == CodeAccessAccept || code == CodeAccessReject || code == CodeAccessChallenge
	msgAuthOffset := -1
	if includeMsgAuth {
		msgAuthOffset = MinPacketLen + len(attrs) + 2
		attrs = appendAttr(attrs, AttrMessageAuthenticator, make([]byte, 16))
	}

	totalLen := MinPacketLen + len(attrs)
	pkt := make([]byte, totalLen)
	pkt[0] = code
	pkt[1] = id
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	copy(pkt[4:20], reqAuth[:])
	copy(pkt[20:], attrs)

	if includeMsgAuth {
		mac := hmac.New(md5.New, []byte(secret))
		mac.Write(pkt)
		copy(pkt[msgAuthOffset:msgAuthOffset+16], mac.Sum(nil))
	}

	// Response Authenticator = MD5(Code + ID + Length + RequestAuth + Attributes + Secret)
	h := md5.New()
	h.Write(pkt)
	h.Write([]byte(secret))
	copy(pkt[4:20], h.Sum(nil))
	return pkt
}

// VerifyHealthProbeResponse validates the RADIUS response authenticator & code.
// Both Access-Accept and Access-Reject prove Cisco ISE RADIUS runtime is alive.
func VerifyHealthProbeResponse(resp []byte, expectedID uint8, reqAuth [16]byte, secret string) (uint8, error) {
	meta, err := ParseMetadata(resp)
	if err != nil {
		return 0, err
	}
	if meta.Identifier != expectedID {
		return 0, fmt.Errorf("radius response identifier mismatch: got %d want %d", meta.Identifier, expectedID)
	}
	if meta.Code != CodeAccessAccept && meta.Code != CodeAccessReject && meta.Code != CodeAccessChallenge {
		return meta.Code, fmt.Errorf("unexpected radius probe response code %d", meta.Code)
	}

	// Verify Response Authenticator: MD5(Code || ID || Length || reqAuth || Attributes || Secret)
	h := md5.New()
	h.Write(resp[0:4])
	h.Write(reqAuth[:])
	h.Write(resp[20:meta.Length])
	h.Write([]byte(secret))
	expected := h.Sum(nil)
	if !hmac.Equal(expected, meta.Authenticator[:]) {
		return meta.Code, errors.New("radius response authenticator verification failed (check shared secret)")
	}
	return meta.Code, nil
}

func appendAttr(dst []byte, attrType uint8, val []byte) []byte {
	if len(val) > 253 {
		val = val[:253]
	}
	dst = append(dst, attrType, byte(len(val)+2))
	dst = append(dst, val...)
	return dst
}
