package meshcore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

type TextMessage struct {
	Destination      byte
	Source           byte
	MAC              [2]byte
	EncryptedPayload []byte
}

func TextMessageFromBytes(data []byte) (*TextMessage, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("%w: text message needs 4 header bytes, have %d", ErrTooShort, len(data))
	}
	return &TextMessage{
		Destination:      data[0],
		Source:           data[1],
		MAC:              [2]byte{data[2], data[3]},
		EncryptedPayload: data[4:],
	}, nil
}

func (t *TextMessage) ToBytes() ([]byte, error) {
	return append([]byte{t.Destination, t.Source, t.MAC[0], t.MAC[1]}, t.EncryptedPayload...), nil
}

func (t *TextMessage) VerifyMAC(sharedSecret []byte) bool {
	return t.Decrypt(sharedSecret) != nil
}

// Decrypt returns the plaintext, or nil if the MAC does not verify.
func (t *TextMessage) Decrypt(sharedSecret []byte) []byte {
	return macDecrypt(sharedSecret, t.MAC, t.EncryptedPayload)
}

// TextFlags returns the TXT_MSG flags byte for a TxtType* constant, as BuildTextPlaintext's flags expects.
func TextFlags(txtType byte) byte { return txtType << 2 }

// BuildTextPlaintext builds a decrypted TXT_MSG payload; flags is the shifted flags byte, so pass TextFlags(txtType).
func BuildTextPlaintext(timestamp time.Time, flags byte, text []byte) []byte {
	buf := make([]byte, 4+1+len(text))
	binary.LittleEndian.PutUint32(buf[:4], uint32(timestamp.Unix()))
	buf[4] = flags
	copy(buf[5:], text)
	return buf
}

// BuildTextPlaintextWithAttempt builds the decrypted TXT_MSG payload for one
// send attempt, encoding the attempt in the low 2 bits of flags (TextFlags(txtType)) and appending a
// [0x00][attempt] tail past attempt 3.
func BuildTextPlaintextWithAttempt(timestamp time.Time, flags byte, text []byte, attempt int) []byte {
	f := (flags &^ 0x03) | byte(attempt&0x03)
	buf := make([]byte, 0, 5+len(text)+2)
	var hdr [5]byte
	binary.LittleEndian.PutUint32(hdr[:4], uint32(timestamp.Unix()))
	hdr[4] = f
	buf = append(buf, hdr[:]...)
	buf = append(buf, text...)
	if attempt > 3 {
		buf = append(buf, 0x00, byte(attempt))
	}
	return buf
}

// BuildSignedTextPlaintext builds a TxtTypeSignedPlain payload, as a room server pushes a post by the author with this public key prefix.
func BuildSignedTextPlaintext(timestamp time.Time, author [4]byte, text []byte, attempt int) []byte {
	return BuildTextPlaintext(timestamp, TextFlags(TxtTypeSignedPlain)|byte(attempt&0x03), append(author[:], text...))
}

// TextPlaintext is a decrypted TXT_MSG payload.
type TextPlaintext struct {
	Timestamp uint32 // the sender's clock, in Unix seconds
	TxtType   byte
	Attempt   int    // from the flags' low two bits, or the tail past attempt 3
	Author    []byte // 4-byte author public key prefix, TxtTypeSignedPlain only
	Text      []byte
}

// ErrInvalidText reports text that MeshCore nodes drop without an ACK; see ValidTextPlaintext.
var ErrInvalidText = errors.New("meshcore: text has control characters, bad UTF-8 or non-zero padding")

// ValidTextPlaintext reports whether MeshCore nodes accept a decrypted TXT_MSG payload: UTF-8 with no control characters
// but tab, CR and LF, then only zero padding and an optional extended attempt byte.
func ValidTextPlaintext(plaintext []byte) bool {
	start := textStart(plaintext)
	if len(plaintext) < start {
		return false
	}
	text := plaintext[start:]
	end := len(cString(text))
	return validText(text[:end]) && validTextPadding(text[end:])
}

// validText is the firmware's check, which unlike utf8.Valid lets overlong forms and surrogates through.
func validText(b []byte) bool {
	for len(b) > 0 {
		n := 0
		switch c := b[0]; {
		case c == '\t', c == '\n', c == '\r', c >= 0x20 && c <= 0x7F:
			n = 1
		case c >= 0xC2 && c <= 0xDF:
			n = 2
		case c >= 0xE0 && c <= 0xEF:
			n = 3
		case c >= 0xF0 && c <= 0xF4:
			n = 4
		}
		if n == 0 || n > len(b) {
			return false
		}
		for _, c := range b[1:n] {
			if c&0xC0 != 0x80 {
				return false
			}
		}
		b = b[n:]
	}
	return true
}

// validTextPadding checks what follows the text, starting at its NUL.
func validTextPadding(b []byte) bool {
	for i, c := range b {
		if c != 0 && (i != 1 || c < 4 || c == 0xFF) {
			return false
		}
	}
	return true
}

// ParseTextPlaintext decodes a decrypted TXT_MSG payload, returning ErrInvalidText for text MeshCore nodes drop.
func ParseTextPlaintext(data []byte) (TextPlaintext, error) {
	if len(data) < 5 {
		return TextPlaintext{}, fmt.Errorf("%w: text message needs 5 bytes, have %d", ErrTooShort, len(data))
	}
	m := TextPlaintext{Timestamp: binary.LittleEndian.Uint32(data[:4]), TxtType: data[4] >> 2, Attempt: int(data[4] & 0x03)}
	start := textStart(data)
	if len(data) < start {
		return TextPlaintext{}, fmt.Errorf("%w: signed text needs %d bytes, have %d", ErrTooShort, start, len(data))
	}
	if !ValidTextPlaintext(data) {
		return TextPlaintext{}, ErrInvalidText
	}
	if start > 5 {
		m.Author = data[5:start]
	}
	end := textEnd(data)
	m.Text = data[start:end]
	if end+1 < len(data) && data[end+1] != 0 {
		m.Attempt = int(data[end+1])
	}
	return m, nil
}

func textStart(p []byte) int {
	if len(p) > 4 && p[4]>>2 == TxtTypeSignedPlain {
		return 9
	}
	return 5
}

// textEnd returns where a TXT_MSG payload's NUL-terminated text ends.
func textEnd(p []byte) int {
	start := min(textStart(p), len(p))
	return start + len(cString(p[start:]))
}

// TextAckHash returns the ACK CRC for a plain text payload, keyed by the sender's public key.
func TextAckHash(plaintext []byte, senderPubKey []byte) uint32 {
	return CalcAckHash(plaintext[:textEnd(plaintext)], senderPubKey)
}

// SignedTextAckHash returns the ACK CRC for a TxtTypeSignedPlain payload, keyed by the receiver's public key.
func SignedTextAckHash(plaintext []byte, receiverPubKey []byte) uint32 {
	return CalcAckHash(plaintext[:textEnd(plaintext)], receiverPubKey)
}

// BuildTextAck builds the 6-byte ACK a receiver sends for a plain text payload: CRC, extended attempt, random.
func BuildTextAck(plaintext []byte, senderPubKey []byte, random byte) []byte {
	var attempt byte
	if i := textEnd(plaintext) + 1; i < len(plaintext) {
		attempt = plaintext[i]
	}
	return append(binary.LittleEndian.AppendUint32(nil, TextAckHash(plaintext, senderPubKey)), attempt, random)
}

func NewTextMessage(self LocalIdentity, peer Identity, plaintext []byte, sharedSecret []byte) (*TextMessage, error) {
	if err := checkPlaintextLen(plaintext, CipherMACSize); err != nil {
		return nil, err
	}
	encrypted, err := EncryptThenMAC(sharedSecret, plaintext)
	if err != nil {
		return nil, err
	}

	var mac [2]byte
	copy(mac[:], encrypted[:cipherMACSize])

	return &TextMessage{
		Destination:      peer.PublicKey()[0],
		Source:           self.PublicKey()[0],
		MAC:              mac,
		EncryptedPayload: encrypted[cipherMACSize:],
	}, nil
}
