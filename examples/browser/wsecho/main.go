// Wsecho is a web server for the guest of the browser example's test
// (../e2e.cjs), which checks with it what a page of the guest's has
// through the SDK's service worker: WebSockets, and redirects from one of
// the guest's ports to another.
//
//	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o DIR/wsecho ./examples/browser/wsecho
//	go run ./examples/browser -files DIR
//
// It listens on 127.0.0.1:8090, and on 8091 for where its /other
// redirects to. /ws is a WebSocket that answers each message with the
// same, and a text message that is a command with what the command asks
// for: "ping" (a ping, and then "pong PAYLOAD" for the page's pong),
// "fragments" (a text message in three frames), "binary N" (N bytes, each
// its index's low byte), "close" (the server's close, 4001 "bye"). As a
// browser's own would, it wants the page's origin to be its own host, and
// takes the subprotocol "echo" where it is offered. It logs the code of
// each close of the page's.
package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const page = `<!doctype html>
<html>
<head>
<meta charset="utf-8">
<title>wsecho</title>
</head>
<body>
<h1>wsecho</h1>
</body>
</html>
`

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, page)
	})
	mux.HandleFunc("/other", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://localhost:8091/there?from=8090", http.StatusFound)
	})
	mux.HandleFunc("/ws", serve)
	other := http.NewServeMux()
	other.HandleFunc("/there", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<h1>port 8091, from %s</h1>", r.URL.Query().Get("from"))
	})
	go func() { log.Fatal(http.ListenAndServe("127.0.0.1:8091", other)) }()
	log.Fatal(http.ListenAndServe("127.0.0.1:8090", mux))
}

func serve(w http.ResponseWriter, r *http.Request) {
	origin, err := url.Parse(r.Header.Get("Origin"))
	if err != nil || origin.Host != r.Host {
		http.Error(w, "an origin that is not this host", http.StatusForbidden)
		return
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || key == "" {
		http.Error(w, "not a WebSocket", http.StatusBadRequest)
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer conn.Close()
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n", base64.StdEncoding.EncodeToString(sum[:]))
	for _, p := range strings.Split(r.Header.Get("Sec-WebSocket-Protocol"), ",") {
		if strings.TrimSpace(p) == "echo" {
			fmt.Fprint(rw, "Sec-WebSocket-Protocol: echo\r\n")
		}
	}
	fmt.Fprint(rw, "\r\n")
	if err := rw.Flush(); err != nil {
		return
	}
	if err := echo(rw.Reader, conn); err != nil && !errors.Is(err, io.EOF) {
		log.Print(err)
	}
}

// echo answers the page's messages until one of the two closes.
func echo(r *bufio.Reader, w net.Conn) error {
	var message []byte
	var kind byte
	for {
		fin, op, payload, err := read(r)
		if err != nil {
			return err
		}
		switch op {
		case 8: // The page's close, which is answered with the same.
			if len(payload) >= 2 {
				log.Printf("the page closed: %d", binary.BigEndian.Uint16(payload))
			}
			return write(w, true, 8, payload)
		case 9:
			if err := write(w, true, 10, payload); err != nil {
				return err
			}
			continue
		case 10:
			if err := write(w, true, 1, []byte("pong "+string(payload))); err != nil {
				return err
			}
			continue
		case 1, 2:
			kind, message = op, payload
		case 0:
			message = append(message, payload...)
		}
		if !fin {
			continue
		}
		text := string(message)
		switch {
		case kind == 1 && text == "ping":
			err = write(w, true, 9, []byte("are you there"))
		case kind == 1 && text == "fragments":
			for i, part := range []string{"in ", "three ", "frames"} {
				op := byte(0)
				if i == 0 {
					op = 1
				}
				if err = write(w, i == 2, op, []byte(part)); err != nil {
					break
				}
			}
		case kind == 1 && strings.HasPrefix(text, "binary "):
			n, _ := strconv.Atoi(text[len("binary "):])
			b := make([]byte, n)
			for i := range b {
				b[i] = byte(i)
			}
			err = write(w, true, 2, b)
		case kind == 1 && text == "close":
			if err := write(w, true, 8, append([]byte{4001 >> 8, 4001 & 0xff}, "bye"...)); err != nil {
				return err
			}
			// The page answers with its own.
			_, _, _, err := read(r)
			return err
		default:
			err = write(w, true, kind, message)
		}
		if err != nil {
			return err
		}
	}
}

// read is a frame of the page's, which is masked.
func read(r *bufio.Reader) (fin bool, op byte, payload []byte, err error) {
	var head [2]byte
	if _, err = io.ReadFull(r, head[:]); err != nil {
		return
	}
	fin, op = head[0]&0x80 != 0, head[0]&0x0f
	if head[1]&0x80 == 0 {
		return false, 0, nil, errors.New("a frame of the page's without a mask")
	}
	n := uint64(head[1] & 0x7f)
	switch n {
	case 126:
		var b [2]byte
		if _, err = io.ReadFull(r, b[:]); err != nil {
			return
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err = io.ReadFull(r, b[:]); err != nil {
			return
		}
		n = binary.BigEndian.Uint64(b[:])
	}
	if n > 64<<20 {
		return false, 0, nil, fmt.Errorf("a frame of %d bytes", n)
	}
	var mask [4]byte
	if _, err = io.ReadFull(r, mask[:]); err != nil {
		return
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(r, payload); err != nil {
		return
	}
	for i := range payload {
		payload[i] ^= mask[i&3]
	}
	return
}

// write sends a frame, which a server does not mask.
func write(w io.Writer, fin bool, op byte, payload []byte) error {
	head := []byte{op}
	if fin {
		head[0] |= 0x80
	}
	switch n := len(payload); {
	case n < 126:
		head = append(head, byte(n))
	case n < 1<<16:
		head = binary.BigEndian.AppendUint16(append(head, 126), uint16(n))
	default:
		head = binary.BigEndian.AppendUint64(append(head, 127), uint64(n))
	}
	_, err := w.Write(append(head, payload...))
	return err
}
