package storage

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jlaffaye/ftp"
)

// The server accepts the login and then leaves lookups and listings unanswered.
func TestFTPOperationsOnAStalledServerEndWithTheContext(t *testing.T) {
	listen := func() net.Listener {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		return listener
	}
	for name, operation := range map[string]func(context.Context, *FTPProvider) error{
		"control connection": func(ctx context.Context, p *FTPProvider) error {
			_, err := p.PathResolves(ctx, "/a")
			return err
		},
		"data connection": func(ctx context.Context, p *FTPProvider) error {
			_, err := p.GetDirectoryListing(ctx, "files", "/")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			control, data := listen(), listen()
			go func() {
				conn, err := control.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				fmt.Fprint(conn, "220 ready\r\n")
				for lines := bufio.NewScanner(conn); lines.Scan(); {
					switch command, _, _ := strings.Cut(lines.Text(), " "); command {
					case "USER":
						fmt.Fprint(conn, "230 logged in\r\n")
					case "EPSV":
						fmt.Fprintf(conn, "229 ok (|||%d|)\r\n", data.Addr().(*net.TCPAddr).Port)
					case "LIST":
						fmt.Fprint(conn, "150 here it comes\r\n")
					case "MLST", "SIZE", "CWD":
					default:
						fmt.Fprint(conn, "200 ok\r\n")
					}
				}
			}()
			provider := &FTPProvider{}
			isControl := true
			client, err := ftp.Dial(control.Addr().String(), ftp.DialWithDialFunc(func(network, address string) (net.Conn, error) {
				conn, err := net.Dial(network, address)
				if err == nil {
					err = provider.track(context.Background(), conn, isControl)
				}
				isControl = false
				return conn, err
			}))
			if err != nil {
				t.Fatal(err)
			}
			if err := client.Login("user", "password"); err != nil {
				t.Fatal(err)
			}
			provider.client = client

			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- operation(ctx, provider) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("error = %v, want context.DeadlineExceeded", err)
				}
				if provider.client != nil {
					t.Error("the closed connection would be used again")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the operation ignores the end of its context")
			}
		})
	}
}
