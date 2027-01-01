package imaptest

import (
	"encoding/base64"
	"strings"
	"unicode/utf16"
)

// modifiedUTF7Encoding is RFC 3501 section 5.1.3 modified BASE64 (',' instead of '/', no padding).
var modifiedUTF7Encoding = base64.NewEncoding("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+,").WithPadding(base64.NoPadding)

// EncodeModifiedUTF7 encodes a UTF-8 mailbox name into RFC 3501 modified UTF-7.
func EncodeModifiedUTF7(s string) string {
	var out strings.Builder
	var nonASCII []rune

	flush := func() {
		if len(nonASCII) == 0 {
			return
		}
		u16 := utf16.Encode(nonASCII)
		b := make([]byte, len(u16)*2)
		for i, v := range u16 {
			b[2*i] = byte(v >> 8)
			b[2*i+1] = byte(v)
		}
		out.WriteByte('&')
		out.WriteString(modifiedUTF7Encoding.EncodeToString(b))
		out.WriteByte('-')
		nonASCII = nonASCII[:0]
	}

	for _, r := range s {
		if r >= 0x20 && r <= 0x7e {
			flush()
			if r == '&' {
				out.WriteString("&-")
			} else {
				out.WriteRune(r)
			}
		} else {
			nonASCII = append(nonASCII, r)
		}
	}
	flush()
	return out.String()
}

// DecodeModifiedUTF7 decodes an RFC 3501 modified UTF-7 mailbox name into UTF-8.
func DecodeModifiedUTF7(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '&' {
			out.WriteByte(s[i])
			i++
			continue
		}
		end := strings.IndexByte(s[i+1:], '-')
		if end < 0 {
			out.WriteString(s[i:])
			break
		}
		if end == 0 {
			out.WriteByte('&')
			i += 2
			continue
		}
		encoded := s[i+1 : i+1+end]
		raw, err := modifiedUTF7Encoding.DecodeString(encoded)
		if err != nil || len(raw)%2 != 0 {
			out.WriteString(s[i : i+2+end])
			i += 2 + end
			continue
		}
		u16 := make([]uint16, len(raw)/2)
		for j := range u16 {
			u16[j] = uint16(raw[2*j])<<8 | uint16(raw[2*j+1])
		}
		for _, r := range utf16.Decode(u16) {
			out.WriteRune(r)
		}
		i += 2 + end
	}
	return out.String()
}
