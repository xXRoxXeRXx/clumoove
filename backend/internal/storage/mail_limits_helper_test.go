package storage

import (
	"net"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

func fetchIdentitiesForTest(t *testing.T, conn net.Conn) []*imapclient.FetchMessageBuffer {
	t.Helper()
	client := imapclient.New(conn, nil)
	defer client.Close()
	var all imap.UIDSet
	all.AddRange(1, 0)
	messages, err := collectMailHeaders(client.Fetch(all, mailIdentityFetchOptions()))
	if err != nil {
		t.Fatal(err)
	}
	return messages
}
