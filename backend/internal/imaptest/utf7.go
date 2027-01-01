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
