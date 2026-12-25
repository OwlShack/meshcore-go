package meshcore

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTextMessageFromBytes(t *testing.T) {
	tests := []struct {
		name                 string
		hex                  string
		wantErr              bool
		wantDestination      byte
		wantSource           byte
		wantMAC              string // hex, 2 bytes
		wantEncryptedPayload string // hex
	}{
		{
			name:                 "basic text message",
			hex:                  "A1B2C3D4E5F6A7B8C9",
			wantDestination:      0xA1,
			wantSource:           0xB2,
			wantMAC:              "C3D4",
			wantEncryptedPayload: "E5F6A7B8C9",
		},
		{
			name:                 "large encrypted payload",
			hex:                  "A3D0E8883A7C376D8CED0FA0C0EB195D505A23D9FADC78379E1DBC44F7BBF8906D7A3302CB266B751B5683F67ECFAB43E0605DAB858896BC74810DDC37E68E436D5E1FB6",
			wantDestination:      0xA3,
			wantSource:           0xD0,
			wantMAC:              "E888",
			wantEncryptedPayload: "3A7C376D8CED0FA0C0EB195D505A23D9FADC78379E1DBC44F7BBF8906D7A3302CB266B751B5683F67ECFAB43E0605DAB858896BC74810DDC37E68E436D5E1FB6",
		},
		{
			name:    "empty input returns error",
			hex:     "",
			wantErr: true,
		},
		{
			name:    "1 byte only missing source",
			hex:     "A1",
			wantErr: true,
		},
		{
			name:    "2 bytes missing MAC",
			hex:     "A1B2",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := hex.DecodeString(tt.hex)
			if err != nil {
				t.Fatalf("bad test hex: %v", err)
			}

			msg, err := TextMessageFromBytes(data)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if msg.Destination != tt.wantDestination {
				t.Errorf("Destination = 0x%02x, want 0x%02x", msg.Destination, tt.wantDestination)
			}
			if msg.Source != tt.wantSource {
				t.Errorf("Source = 0x%02x, want 0x%02x", msg.Source, tt.wantSource)
			}
			if tt.wantMAC != "" {
				if got := hex.EncodeToString(msg.MAC[:]); !strings.EqualFold(got, tt.wantMAC) {
					t.Errorf("MAC = %s, want %s", got, tt.wantMAC)
				}
			}
			if tt.wantEncryptedPayload != "" {
				if got := hex.EncodeToString(msg.EncryptedPayload); !strings.EqualFold(got, tt.wantEncryptedPayload) {
					t.Errorf("EncryptedPayload = %s, want %s", got, tt.wantEncryptedPayload)
				}
			}
		})
	}
}

func TestTextMessageDecrypt(t *testing.T) {
	t.Run("wrong shared secret returns nil", func(t *testing.T) {
		_, aliceSeed, _ := generateTestKeyPair(t)
		_, bobSeed, _ := generateTestKeyPair(t)
		_, _, carolPub := generateTestKeyPair(t)

		sharedAliceBob, err := DeriveSharedSecret(aliceSeed, carolPub)
		if err != nil {
			t.Fatalf("deriving alice-carol secret: %v", err)
		}

		plaintext := []byte("hello bob")
		encrypted, err := EncryptThenMAC(sharedAliceBob, plaintext)
		if err != nil {
			t.Fatalf("encrypting: %v", err)
		}

		msg := &TextMessage{
			Destination:      0xAA,
			Source:           0xBB,
			MAC:              [2]byte{encrypted[0], encrypted[1]},
			EncryptedPayload: encrypted[2:],
		}

		wrongSecret, err := DeriveSharedSecret(bobSeed, carolPub)
		if err != nil {
			t.Fatalf("deriving wrong secret: %v", err)
		}

		got := msg.Decrypt(wrongSecret)
		if got != nil {
			t.Errorf("Decrypt() with wrong key = %x, want nil", got)
		}
	})

	t.Run("correct shared secret recovers plaintext", func(t *testing.T) {
		_, aliceSeed, alicePub := generateTestKeyPair(t)
		_, bobSeed, bobPub := generateTestKeyPair(t)

		sharedAlice, err := DeriveSharedSecret(aliceSeed, bobPub)
		if err != nil {
			t.Fatalf("deriving alice secret: %v", err)
		}
		sharedBob, err := DeriveSharedSecret(bobSeed, alicePub)
		if err != nil {
			t.Fatalf("deriving bob secret: %v", err)
		}

		plaintext := []byte("hello from alice")
		encrypted, err := EncryptThenMAC(sharedAlice, plaintext)
		if err != nil {
			t.Fatalf("encrypting: %v", err)
		}

		msg := &TextMessage{
			Destination:      0xAA,
			Source:           0xBB,
			MAC:              [2]byte{encrypted[0], encrypted[1]},
			EncryptedPayload: encrypted[2:],
		}

		got := msg.Decrypt(sharedBob)
		if got == nil {
			t.Fatal("Decrypt() returned nil, expected plaintext")
		}
		gotTrimmed := strings.TrimRight(string(got), "\x00")
		if gotTrimmed != string(plaintext) {
			t.Errorf("Decrypt() = %q, want %q", gotTrimmed, plaintext)
		}
	})
}

func TestTextMessageVerifyMAC(t *testing.T) {
	_, aliceSeed, alicePub := generateTestKeyPair(t)
	_, bobSeed, bobPub := generateTestKeyPair(t)
	_, _, carolPub := generateTestKeyPair(t)

	sharedAlice, err := DeriveSharedSecret(aliceSeed, bobPub)
	if err != nil {
		t.Fatalf("deriving alice secret: %v", err)
	}

	plaintext := []byte("verify me")
	encrypted, err := EncryptThenMAC(sharedAlice, plaintext)
	if err != nil {
		t.Fatalf("encrypting: %v", err)
	}

	msg := &TextMessage{
		Destination:      0xAA,
		Source:           0xBB,
		MAC:              [2]byte{encrypted[0], encrypted[1]},
		EncryptedPayload: encrypted[2:],
	}

	t.Run("valid shared secret", func(t *testing.T) {
		sharedBob, err := DeriveSharedSecret(bobSeed, alicePub)
		if err != nil {
			t.Fatalf("deriving bob secret: %v", err)
		}
		if !msg.VerifyMAC(sharedBob) {
			t.Error("VerifyMAC() = false, want true")
		}
	})

	t.Run("wrong shared secret", func(t *testing.T) {
		wrongSecret, err := DeriveSharedSecret(bobSeed, carolPub)
		if err != nil {
			t.Fatalf("deriving wrong secret: %v", err)
		}
		if msg.VerifyMAC(wrongSecret) {
			t.Error("VerifyMAC() = true, want false")
		}
	})
}

func TestTextMessageEncryptDecryptRoundTrip(t *testing.T) {
	_, aliceSeed, alicePub := generateTestKeyPair(t)
	_, bobSeed, bobPub := generateTestKeyPair(t)

	sharedAlice, err := DeriveSharedSecret(aliceSeed, bobPub)
	if err != nil {
		t.Fatalf("deriving alice secret: %v", err)
	}
	sharedBob, err := DeriveSharedSecret(bobSeed, alicePub)
	if err != nil {
		t.Fatalf("deriving bob secret: %v", err)
	}

	plaintext := []byte("full round trip test message")
	encrypted, err := EncryptThenMAC(sharedAlice, plaintext)
	if err != nil {
		t.Fatalf("encrypting: %v", err)
	}

	msg := &TextMessage{
		Destination:      0xAA,
		Source:           0xBB,
		MAC:              [2]byte{encrypted[0], encrypted[1]},
		EncryptedPayload: encrypted[2:],
	}

	wire, err := msg.ToBytes()
	if err != nil {
		t.Fatalf("ToBytes(): %v", err)
	}

	decoded, err := TextMessageFromBytes(wire)
	if err != nil {
		t.Fatalf("TextMessageFromBytes(): %v", err)
	}

	if decoded.Destination != msg.Destination {
		t.Errorf("Destination = 0x%02x, want 0x%02x", decoded.Destination, msg.Destination)
	}
	if decoded.Source != msg.Source {
		t.Errorf("Source = 0x%02x, want 0x%02x", decoded.Source, msg.Source)
	}

	if !decoded.VerifyMAC(sharedBob) {
		t.Fatal("VerifyMAC() failed after round trip")
	}

	got := decoded.Decrypt(sharedBob)
	if got == nil {
		t.Fatal("Decrypt() returned nil after round trip")
	}
	gotTrimmed := strings.TrimRight(string(got), "\x00")
	if gotTrimmed != string(plaintext) {
		t.Errorf("Decrypt() = %q, want %q", gotTrimmed, plaintext)
	}
}

func generateTestKeyPair(t *testing.T) (ed25519.PrivateKey, []byte, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generating key pair: %v", err)
	}
	return priv, priv.Seed(), []byte(pub)
}

func TestTextMessageToBytes(t *testing.T) {
	tests := []struct {
		name    string
		msg     TextMessage
		wantHex string
	}{
		{
			name: "minimal payload",
			msg: TextMessage{
				Destination:      0xA1,
				Source:           0xB2,
				MAC:              [2]byte{0xC3, 0xD4},
				EncryptedPayload: []byte{0xE5, 0xF6, 0xA7, 0xB8, 0xC9},
			},
			wantHex: "A1B2C3D4E5F6A7B8C9",
		},
		{
			name: "single block payload",
			msg: TextMessage{
				Destination: 0x00,
				Source:      0xFF,
				MAC:         [2]byte{0x12, 0x34},
				EncryptedPayload: []byte{
					0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
					0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10,
				},
			},
			wantHex: "00FF12340102030405060708090A0B0C0D0E0F10",
		},
		{
			name: "empty payload",
			msg: TextMessage{
				Destination:      0xDE,
				Source:           0xAD,
				MAC:              [2]byte{0xBE, 0xEF},
				EncryptedPayload: []byte{},
			},
			wantHex: "DEADBEEF",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.msg.ToBytes()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotHex := hex.EncodeToString(got); !strings.EqualFold(gotHex, tt.wantHex) {
				t.Errorf("ToBytes() = %s, want %s", gotHex, tt.wantHex)
			}
		})
	}
}

func TestBuildTextPlaintextWithAttempt(t *testing.T) {
	ts := time.Unix(0x01020304, 0)
	text := []byte("hi")

	if got, want := BuildTextPlaintextWithAttempt(ts, 0, text, 0), BuildTextPlaintext(ts, 0, text); !bytes.Equal(got, want) {
		t.Errorf("attempt 0 = %x, want %x", got, want)
	}

	const txtType = 1 // TXT_TYPE_CLI_DATA
	flags := byte(txtType << 2)
	p2 := BuildTextPlaintextWithAttempt(ts, flags, text, 2)
	if want := (flags &^ 0x03) | 2; p2[4] != want {
		t.Errorf("attempt 2 flags = 0x%02x, want 0x%02x", p2[4], want)
	}
	if len(p2) != 5+len(text) {
		t.Errorf("attempt 2 len = %d, want %d (no tail)", len(p2), 5+len(text))
	}

	// Low bits wrap at attempt 4 (4&3 == 0), so the [0x00][attempt] tail is what keeps the hash unique.
	p4 := BuildTextPlaintextWithAttempt(ts, 0, text, 4)
	if len(p4) != 5+len(text)+2 {
		t.Fatalf("attempt 4 len = %d, want %d (tail)", len(p4), 5+len(text)+2)
	}
	if p4[4]&0x03 != 0 {
		t.Errorf("attempt 4 low flag bits = %d, want 0", p4[4]&0x03)
	}
	if p4[len(p4)-2] != 0x00 || p4[len(p4)-1] != 4 {
		t.Errorf("attempt 4 tail = [%02x %02x], want [00 04]", p4[len(p4)-2], p4[len(p4)-1])
	}

	seen := map[string]bool{}
	for a := 0; a <= 5; a++ {
		key := string(BuildTextPlaintextWithAttempt(ts, 0, text, a))
		if seen[key] {
			t.Errorf("attempt %d produced a duplicate payload", a)
		}
		seen[key] = true
	}
}

func TestNewTextMessage(t *testing.T) {
	var aSeed, bSeed [ed25519.SeedSize]byte
	aSeed[0], bSeed[0] = 1, 2
	alice, bob := NewLocalIdentityFromSeed(aSeed), NewLocalIdentityFromSeed(bSeed)
	shared, err := alice.SharedSecret(bob.Identity)
	if err != nil {
		t.Fatal(err)
	}
	plain := BuildTextPlaintext(time.Unix(1700000000, 0), 0, []byte("hi bob"))

	tm, err := NewTextMessage(alice, bob.Identity, plain, shared)
	if err != nil {
		t.Fatal(err)
	}
	if tm.Destination != bob.PublicKey()[0] || tm.Source != alice.PublicKey()[0] {
		t.Fatalf("dest 0x%02x src 0x%02x", tm.Destination, tm.Source)
	}
	if len(tm.EncryptedPayload)%16 != 0 {
		t.Fatalf("ciphertext %d bytes, want block multiple", len(tm.EncryptedPayload))
	}
	bobShared, _ := bob.SharedSecret(alice.Identity)
	got := tm.Decrypt(bobShared)
	if !bytes.Equal(got[:len(plain)], plain) {
		t.Fatalf("Decrypt = %x, want prefix %x", got, plain)
	}
	wire, _ := tm.ToBytes()
	if !bytes.Equal(wire[:4], []byte{tm.Destination, tm.Source, tm.MAC[0], tm.MAC[1]}) || !bytes.Equal(wire[4:], tm.EncryptedPayload) {
		t.Fatalf("ToBytes = %x", wire)
	}
	back, err := TextMessageFromBytes(wire)
	if err != nil || back.MAC != tm.MAC || !bytes.Equal(back.EncryptedPayload, tm.EncryptedPayload) {
		t.Fatalf("FromBytes(ToBytes()) = %+v err %v", back, err)
	}
}

func TestValidTextPlaintext(t *testing.T) {
	plain := func(s string) []byte { return append([]byte{1, 2, 3, 4, 0}, s...) }
	signed := func(s string) []byte { return append([]byte{1, 2, 3, 4, TxtTypeSignedPlain << 2}, s...) }
	for _, tc := range []struct {
		name string
		data []byte
		want bool
	}{
		{"ascii", plain("hi there~"), true},
		{"tab cr lf", plain("a\tb\r\nc"), true},
		{"delete is allowed", plain("a\x7f"), true},
		{"empty", plain(""), true},
		{"multibyte", plain("Kia ora \xc4\x81 \xe2\x82\xac \xf0\x9f\x98\x80"), true},
		{"zero padding", plain("hi\x00\x00\x00"), true},
		{"extended attempt", plain("hi\x00\x04\x00"), true},
		{"attempt 254", plain("hi\x00\xfe"), true},
		{"firmware lets overlong through", plain("\xe0\x80\x80"), true},
		{"firmware lets surrogates through", plain("\xed\xa0\x80"), true},
		{"signed author is not text", signed("\x01\x00\xff\x02post"), true},

		{"escape", plain("a\x1b[2J"), false},
		{"below space", plain("a\x1f"), false},
		{"stray continuation", plain("a\x80"), false},
		{"overlong two byte lead", plain("\xc1\x81"), false},
		{"lead past f4", plain("\xf5\x80\x80\x80"), false},
		{"truncated rune", plain("a\xe2\x82"), false},
		{"rune cut by NUL", plain("a\xe2\x82\x00"), false},
		{"attempt 3", plain("hi\x00\x03"), false},
		{"attempt 255", plain("hi\x00\xff"), false},
		{"text after padding", plain("hi\x00\x00\x04"), false},
		{"text after attempt", plain("hi\x00\x04\x04"), false},
		{"signed bad text", signed("abcd\x01"), false},
		{"signed without author", signed("abc"), false},
		{"short", []byte{1, 2, 3, 4}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidTextPlaintext(tc.data); got != tc.want {
				t.Fatalf("ValidTextPlaintext(% x) = %v, want %v", tc.data, got, tc.want)
			}
			if _, err := ParseTextPlaintext(tc.data); (err == nil) != tc.want {
				t.Fatalf("ParseTextPlaintext err = %v, want ok=%v", err, tc.want)
			}
		})
	}
	if _, err := ParseTextPlaintext(plain("\x01")); !errors.Is(err, ErrInvalidText) {
		t.Errorf("control character: err = %v, want ErrInvalidText", err)
	}
	if _, err := ParseTextPlaintext(signed("abc")); !errors.Is(err, ErrTooShort) || errors.Is(err, ErrInvalidText) {
		t.Errorf("short signed text: err = %v, want only ErrTooShort", err)
	}
}
