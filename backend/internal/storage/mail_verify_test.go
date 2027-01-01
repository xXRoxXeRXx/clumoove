package storage

import (
	"bytes"
	"encoding/base64"
	"io"
	"strings"
	"testing"
)

func TestCompareMailContent_HarmlessServerRewritesMatch(t *testing.T) {
	t.Run("added server headers, folded headers, and CRLF normalization", func(t *testing.T) {
		source := strings.Join([]string{
			"From: Alice <alice@example.com>",
			"To: Bob <bob@example.com>",
			"Subject: Quarterly Report",
			"Date: Mon, 05 Jan 2026 09:30:00 +0000",
			"Message-ID: <msg-1@example.com>",
			"Content-Type: text/plain; charset=utf-8",
			"",
			"Hello Bob,",
			"Line two of the message.",
		}, "\n")

		target := strings.Join([]string{
			"Return-Path: <alice@example.com>",
			"Received: from mx.source.example by mx.target.example; Mon, 5 Jan 2026 09:30:01 +0000",
			"X-Target-Processed: yes",
			"From: Alice",
			" <alice@example.com>",
			"To: Bob <bob@example.com>",
			"Subject: =?UTF-8?Q?Quarterly_Report?=",
			"Date: Mon, 5 Jan 2026 10:30:00 +0100",
			"Message-Id: <MSG-1@example.com>",
			"Content-Type: text/plain; charset=utf-8",
			"",
			"Hello Bob,",
			"Line two of the message.",
		}, "\r\n")

		srcDigest, err := DigestMailContent(strings.NewReader(source))
		if err != nil {
			t.Fatalf("DigestMailContent(source) failed: %v", err)
		}
		dstDigest, err := DigestMailContent(strings.NewReader(target))
		if err != nil {
			t.Fatalf("DigestMailContent(target) failed: %v", err)
		}

		diff := CompareMailContent(srcDigest, dstDigest)
		if !diff.Equal {
			t.Fatalf("expected harmless rewrite to match, got diff: %s", diff.Reason)
		}
	})

	t.Run("changed MIME boundary and transfer encoding for text and attachment", func(t *testing.T) {
		attachmentBytes := []byte("PDF-BINARY-PAYLOAD-\x00\x01\x02\xff-END")
		attachmentB64 := base64.StdEncoding.EncodeToString(attachmentBytes)

		source := strings.Join([]string{
			"From: Alice <alice@example.com>",
			"To: Bob <bob@example.com>",
			"Subject: Invoice",
			"Date: Mon, 05 Jan 2026 09:30:00 +0000",
			"Message-ID: <inv-1@example.com>",
			"MIME-Version: 1.0",
			`Content-Type: multipart/mixed; boundary="BOUND_SRC"`,
			"",
			"--BOUND_SRC",
			"Content-Type: text/plain; charset=utf-8",
			"Content-Transfer-Encoding: 7bit",
			"",
			"Please see attached invoice.",
			"--BOUND_SRC",
			`Content-Type: application/pdf; name="invoice.pdf"`,
			`Content-Disposition: attachment; filename="invoice.pdf"`,
			"Content-Transfer-Encoding: base64",
			"",
			attachmentB64,
			"--BOUND_SRC--",
			"",
		}, "\r\n")

		// Target server rewrites boundary, wraps base64 lines, and re-encodes text as quoted-printable.
		target := strings.Join([]string{
			"X-Server-Rewrite: exchange",
			"From: Alice <alice@example.com>",
			"To: Bob <bob@example.com>",
			"Subject: Invoice",
			"Date: Mon, 05 Jan 2026 09:30:00 +0000",
			"Message-ID: <inv-1@example.com>",
			"MIME-Version: 1.0",
			`Content-Type: multipart/mixed; boundary="NEW_BOUND_999"`,
			"",
			"--NEW_BOUND_999",
			"Content-Type: text/plain; charset=utf-8",
			"Content-Transfer-Encoding: quoted-printable",
			"",
			"Please see =",
			"attached invoice.",
			"--NEW_BOUND_999",
			`Content-Type: application/pdf; name="invoice.pdf"`,
			`Content-Disposition: attachment; filename="invoice.pdf"`,
			"Content-Transfer-Encoding: base64",
			"",
			attachmentB64[:12],
			attachmentB64[12:],
			"--NEW_BOUND_999--",
			"",
		}, "\r\n")

		srcDigest, err := DigestMailContent(strings.NewReader(source))
		if err != nil {
			t.Fatalf("DigestMailContent(source) failed: %v", err)
		}
		dstDigest, err := DigestMailContent(strings.NewReader(target))
		if err != nil {
			t.Fatalf("DigestMailContent(target) failed: %v", err)
		}

		diff := CompareMailContent(srcDigest, dstDigest)
		if !diff.Equal {
			t.Fatalf("expected MIME re-encoding rewrite to match, got diff: %s", diff.Reason)
		}
	})
}

func TestCompareMailContent_DetectsRealDamage(t *testing.T) {
	baseAttachment := base64.StdEncoding.EncodeToString([]byte("original-attachment-bytes-123456"))
	baseMsg := strings.Join([]string{
		"From: Alice <alice@example.com>",
		"To: Bob <bob@example.com>",
		"Subject: Contract",
		"Date: Mon, 05 Jan 2026 09:30:00 +0000",
		"Message-ID: <contract-1@example.com>",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="B1"`,
		"",
		"--B1",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Signed contract text.",
		"--B1",
		`Content-Type: application/pdf; name="contract.pdf"`,
		`Content-Disposition: attachment; filename="contract.pdf"`,
		"Content-Transfer-Encoding: base64",
		"",
		baseAttachment,
		"--B1--",
		"",
	}, "\r\n")

	srcDigest, err := DigestMailContent(strings.NewReader(baseMsg))
	if err != nil {
		t.Fatalf("DigestMailContent(source) failed: %v", err)
	}

	cases := []struct {
		name    string
		mutated string
	}{
		{
			name:    "modified subject header",
			mutated: strings.Replace(baseMsg, "Subject: Contract", "Subject: Corrupted", 1),
		},
		{
			name:    "modified text body",
			mutated: strings.Replace(baseMsg, "Signed contract text.", "Truncated contract", 1),
		},
		{
			name:    "corrupted attachment bytes",
			mutated: strings.Replace(baseMsg, baseAttachment, base64.StdEncoding.EncodeToString([]byte("damaged-attachment-bytes-123456")), 1),
		},
		{
			name: "missing attachment",
			mutated: strings.Join([]string{
				"From: Alice <alice@example.com>",
				"To: Bob <bob@example.com>",
				"Subject: Contract",
				"Date: Mon, 05 Jan 2026 09:30:00 +0000",
				"Message-ID: <contract-1@example.com>",
				"MIME-Version: 1.0",
				`Content-Type: multipart/mixed; boundary="B1"`,
				"",
				"--B1",
				"Content-Type: text/plain; charset=utf-8",
				"",
				"Signed contract text.",
				"--B1--",
				"",
			}, "\r\n"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dstDigest, err := DigestMailContent(strings.NewReader(tc.mutated))
			if err != nil {
				// Parse error on damaged target is also a detected failure.
				return
			}
			diff := CompareMailContent(srcDigest, dstDigest)
			if diff.Equal {
				t.Fatalf("expected damage (%s) to be detected, but comparison reported equal", tc.name)
			}
			if diff.Reason == "" {
				t.Fatalf("expected non-empty diff reason for %s", tc.name)
			}
		})
	}
}

func TestDigestMailContent_StreamsLargeAttachmentWithoutBufferingWholeBody(t *testing.T) {
	// Stream a 24 MiB base64 attachment generated on the fly (never allocated as one buffer).
	const rawChunkSize = 3 * 1024 // divisible by 3 -> 4096 bytes base64 per chunk
	const chunks = 6 * 1024       // 18 MiB raw -> 24 MiB base64

	makeStream := func(corruptChunk int) io.Reader {
		prefix := strings.Join([]string{
			"From: sender@example.com",
			"To: recipient@example.com",
			"Subject: Large Attachment",
			"Date: Tue, 06 Jan 2026 12:00:00 +0000",
			"Message-ID: <large-1@example.com>",
			"MIME-Version: 1.0",
			`Content-Type: multipart/mixed; boundary="LARGE"`,
			"",
			"--LARGE",
			"Content-Type: text/plain",
			"",
			"See big file.",
			"--LARGE",
			`Content-Type: application/octet-stream; name="big.bin"`,
			`Content-Disposition: attachment; filename="big.bin"`,
			"Content-Transfer-Encoding: base64",
			"",
			"",
		}, "\r\n")
		suffix := "\r\n--LARGE--\r\n"

		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			if _, err := io.WriteString(pw, prefix); err != nil {
				return
			}
			chunk := bytes.Repeat([]byte("ABC"), rawChunkSize/3)
			corrupt := bytes.Repeat([]byte("XYZ"), rawChunkSize/3)
			enc := make([]byte, base64.StdEncoding.EncodedLen(rawChunkSize))
			encCorrupt := make([]byte, base64.StdEncoding.EncodedLen(rawChunkSize))
			base64.StdEncoding.Encode(enc, chunk)
			base64.StdEncoding.Encode(encCorrupt, corrupt)
			for i := 0; i < chunks; i++ {
				data := enc
				if i == corruptChunk {
					data = encCorrupt
				}
				if _, err := pw.Write(data); err != nil {
					return
				}
				if _, err := pw.Write([]byte("\r\n")); err != nil {
					return
				}
			}
			_, _ = io.WriteString(pw, suffix)
		}()
		return pr
	}

	srcDigest, err := DigestMailContent(makeStream(-1))
	if err != nil {
		t.Fatalf("DigestMailContent(source) failed: %v", err)
	}
	sameDigest, err := DigestMailContent(makeStream(-1))
	if err != nil {
		t.Fatalf("DigestMailContent(same) failed: %v", err)
	}
	if diff := CompareMailContent(srcDigest, sameDigest); !diff.Equal {
		t.Fatalf("expected identical large attachment to match, got: %s", diff.Reason)
	}

	damagedDigest, err := DigestMailContent(makeStream(chunks / 2))
	if err != nil {
		t.Fatalf("DigestMailContent(damaged) failed: %v", err)
	}
	if diff := CompareMailContent(srcDigest, damagedDigest); diff.Equal {
		t.Fatalf("expected damaged large attachment to be detected")
	}
}
