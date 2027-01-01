package storage

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/jlaffaye/ftp"
)

// serveFTPLookups answers the lookups of one control connection. The server ignores
// case and holds the file /Report.txt and the folder /Docs.
func serveFTPLookups(conn net.Conn, mlst bool) {
	defer conn.Close()
	reply := func(text string) { fmt.Fprintf(conn, "%s\r\n", text) }
	reply("220 ready")
	for lines := bufio.NewScanner(conn); lines.Scan(); {
		command, argument, _ := strings.Cut(lines.Text(), " ")
		isFile, isDir := strings.EqualFold(argument, "/Report.txt"), strings.EqualFold(argument, "/Docs")
		switch {
		case command == "FEAT" && mlst:
			reply("211-Features\r\n MLST type*;size*;\r\n211 End")
		case command == "USER":
			reply("230 logged in")
		case command == "TYPE":
			reply("200 ok")
		case command == "SIZE" && argument == "/denied":
			reply("451 local error")
		case command == "SIZE" && isFile:
			reply("213 1")
		case command == "CWD" && isDir:
			reply("250 ok")
		case command == "MLST" && mlst && isFile:
			reply("250-Details\r\n Type=file;Size=1; " + argument + "\r\n250 End")
		case command == "MLST" && mlst && isDir:
			reply("250-Details\r\n Type=dir; " + argument + "\r\n250 End")
		case command == "SIZE", command == "CWD", command == "MLST" && mlst:
			reply("550 not found")
		default:
			reply("502 not implemented")
		}
	}
}

// A search in a listing would hide that the server ignores case.
func TestFTPPathResolvesAsksTheServer(t *testing.T) {
	for _, mlst := range []bool{true, false} {
		t.Run(fmt.Sprintf("MLST %v", mlst), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			go func() {
				if conn, err := listener.Accept(); err == nil {
					serveFTPLookups(conn, mlst)
				}
			}()
			client, err := ftp.Dial(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer client.Quit()
			if err := client.Login("user", "password"); err != nil {
				t.Fatal(err)
			}
			provider := &FTPProvider{client: client}
			for name, want := range map[string]bool{
				"/Report.txt": true, "/rEPORT.TXT": true, "/Docs": true, "/dOCS": true, "/missing": false,
			} {
				if got, err := PathResolves(context.Background(), provider, name); err != nil || got != want {
					t.Errorf("PathResolves(%q) = (%v, %v), want %v", name, got, err, want)
				}
			}
			if !mlst {
				if _, err := PathResolves(context.Background(), provider, "/denied"); err == nil {
					t.Error("an unclear reply must be an error")
				}
			}
		})
	}
}
