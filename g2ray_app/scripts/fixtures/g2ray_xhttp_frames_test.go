package splithttp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	gonet "net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/testing/servers/tcp"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/stat"
)

func setG2RayDuration(t *testing.T, target *tunable, value time.Duration) {
	previous := target.get()
	target.value.Store(int64(value))
	t.Cleanup(func() { target.value.Store(int64(previous)) })
}

func g2rayFrame(payload []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(payload))), payload...)
}

func TestG2RayXHTTPFramesPreserveBytes(t *testing.T) {
	var raw, want bytes.Buffer
	for i, size := range []int{1, 0, 8192, maxDownlinkFrame, 0, 0, 5} {
		payload := bytes.Repeat([]byte{byte(i + 1)}, size)
		want.Write(payload)
		raw.Write(g2rayFrame(payload))
	}
	complete := binary.BigEndian.AppendUint32(bytes.Clone(raw.Bytes()), downlinkEndFrame)
	for name, source := range map[string]io.Reader{
		"whole": bytes.NewReader(complete), "bytewise": iotest.OneByteReader(bytes.NewReader(complete)),
		"data with EOF": iotest.DataErrReader(bytes.NewReader(complete)),
	} {
		got, err := io.ReadAll(&framedDownlinkReader{ReadCloser: io.NopCloser(source)})
		if err != nil || !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("%s: %d of %d bytes, err=%v", name, len(got), want.Len(), err)
		}
	}
	// Without the end frame every ending is a cut, also one between two frames.
	for cut := 0; cut <= raw.Len(); cut += max(1, min(997, raw.Len()-cut)) {
		for _, source := range []io.Reader{bytes.NewReader(raw.Bytes()[:cut]), iotest.DataErrReader(bytes.NewReader(raw.Bytes()[:cut]))} {
			got, err := io.ReadAll(&framedDownlinkReader{ReadCloser: io.NopCloser(source)})
			if err != io.ErrUnexpectedEOF || !bytes.HasPrefix(want.Bytes(), got) {
				t.Fatalf("a cut at %d of %d gave %d bytes and %v", cut, raw.Len(), len(got), err)
			}
		}
	}
	oversized := binary.BigEndian.AppendUint32(nil, maxDownlinkFrame+1)
	if _, err := io.ReadAll(&framedDownlinkReader{ReadCloser: io.NopCloser(bytes.NewReader(oversized))}); err == nil {
		t.Fatal("an oversized frame was accepted")
	}
}

func startG2RayXHTTPServer(t *testing.T) (string, <-chan stat.Connection) {
	conns := make(chan stat.Connection, 64)
	port := tcp.PickPort()
	listener, err := ListenXH(context.Background(), net.LocalHostIP, port, &internet.MemoryStreamConfig{
		ProtocolName: "splithttp", ProtocolSettings: &Config{Path: "/"},
	}, func(c stat.Connection) { conns <- c })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return "http://127.0.0.1:" + port.String() + "/", conns
}

func askG2RayServer(t *testing.T, method, url, session string, headers ...string) (*http.Response, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	request, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	(&Config{Path: "/"}).FillStreamRequest(request, session, "")
	for i := 0; i < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	return response, cancel
}

func openG2RayDownload(t *testing.T, url, session string, headers ...string) (*framedDownlinkReader, int64, context.CancelFunc) {
	response, cancel := askG2RayServer(t, http.MethodGet, url, session, append(headers, downlinkFramesHeader, downlinkFramesVersion)...)
	if response.StatusCode != http.StatusOK || !offersDownlinkFrames(response.Header) {
		t.Fatalf("status %d, headers %v", response.StatusCode, response.Header)
	}
	at, err := strconv.ParseInt(response.Header.Get(downlinkAtHeader), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return &framedDownlinkReader{ReadCloser: response.Body}, at, cancel
}

func readG2RayBytes(t *testing.T, r io.Reader, want string) {
	t.Helper()
	got := make([]byte, len(want))
	if n, err := io.ReadFull(r, got); err != nil || string(got) != want {
		t.Fatalf("got %q, err=%v; want %q", got[:n], err, want)
	}
}

func writeG2RayBytes(t *testing.T, c io.Writer, data string) {
	t.Helper()
	if n, err := c.Write([]byte(data)); n != len(data) || err != nil {
		t.Fatalf("wrote %d of %d: %v", n, len(data), err)
	}
}

func waitG2RayClosed(t *testing.T, c io.Reader, limit time.Duration) time.Duration {
	t.Helper()
	start, closed := time.Now(), make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, c); close(closed) }()
	select {
	case <-closed:
	case <-time.After(limit):
		t.Fatal("the server connection stayed open")
	}
	return time.Since(start)
}

func TestG2RayXHTTPServerFramesOnlyWhenOffered(t *testing.T) {
	setG2RayDuration(t, downlinkHeartbeat, 30*time.Millisecond)
	url, conns := startG2RayXHTTPServer(t)

	framed, at, _ := openG2RayDownload(t, url, "framed-session")
	idle := make([]byte, 12)
	if _, err := io.ReadFull(framed.ReadCloser, idle); err != nil || at != 0 || !bytes.Equal(idle, make([]byte, 12)) {
		t.Fatalf("idle stream at %d carried %x, err=%v; want three empty frames", at, idle, err)
	}
	server := <-conns
	writeG2RayBytes(t, server, "after idle")
	readG2RayBytes(t, framed, "after idle")
	_ = server.Close()
	if n, err := framed.Read(idle); n != 0 || err != io.EOF {
		t.Fatalf("a finished stream gave %d bytes and %v", n, err)
	}

	raw, _ := askG2RayServer(t, http.MethodGet, url, "raw-session")
	if raw.Header.Get(downlinkFramesHeader) != "" {
		t.Fatal("frames were enabled for a client that did not offer them")
	}
	server = <-conns
	time.Sleep(100 * time.Millisecond)
	writeG2RayBytes(t, server, "raw bytes")
	_ = server.Close()
	if got, err := io.ReadAll(raw.Body); err != nil || string(got) != "raw bytes" {
		t.Fatalf("raw stream changed: %q, err=%v", got, err)
	}
}

func TestG2RayXHTTPDownloadContinuesAfterCut(t *testing.T) {
	url, conns := startG2RayXHTTPServer(t)
	first, _, cut := openG2RayDownload(t, url, "s")
	server := <-conns
	writeG2RayBytes(t, server, "0123456789")
	readG2RayBytes(t, first, "01234")
	cut()
	writeG2RayBytes(t, server, "abc") // written while nothing is attached

	second, at, _ := openG2RayDownload(t, url, "s", downlinkFromHeader, "5")
	if at != 5 {
		t.Fatalf("resumed at %d", at)
	}
	readG2RayBytes(t, second, "56789abc")

	// A planned move: the old GET ends at the byte where the new one starts.
	third, at, _ := openG2RayDownload(t, url, "s", downlinkFromHeader, downlinkNext)
	if at != 13 {
		t.Fatalf("moved at %d", at)
	}
	if rest, err := io.ReadAll(second); len(rest) != 0 || err != io.ErrUnexpectedEOF {
		t.Fatalf("the retired GET carried %q and ended with %v", rest, err)
	}
	writeG2RayBytes(t, server, "tail")
	_ = server.Close()
	if rest, err := io.ReadAll(third); string(rest) != "tail" || err != nil {
		t.Fatalf("got %q, %v", rest, err)
	}
	// The end itself can be lost on the way, so it is still available.
	again, _, _ := openG2RayDownload(t, url, "s", downlinkFromHeader, "15")
	if rest, err := io.ReadAll(again); string(rest) != "il" || err != nil {
		t.Fatalf("got %q, %v", rest, err)
	}
	if len(conns) != 0 {
		t.Fatal("a continued download created another connection")
	}
}

func TestG2RayXHTTPServerRefusesImpossibleOffsets(t *testing.T) {
	url, conns := startG2RayXHTTPServer(t)
	stream, _, _ := openG2RayDownload(t, url, "s")
	server := <-conns
	writeG2RayBytes(t, server, "0123456789")
	readG2RayBytes(t, stream, "0123456789")
	if r, _ := askG2RayServer(t, http.MethodPost, url, "s", downlinkAckHeader, "8"); r.StatusCode != http.StatusOK {
		t.Fatalf("ack status %d", r.StatusCode)
	}
	for _, c := range [][3]string{
		{http.MethodGet, "s", "7"}, {http.MethodGet, "s", "11"}, {http.MethodGet, "s", "-1"}, {http.MethodGet, "s", "x"},
		{http.MethodGet, "unknown", "0"}, {http.MethodGet, "unknown", downlinkNext},
	} {
		if r, _ := askG2RayServer(t, c[0], url, c[1], downlinkFromHeader, c[2]); r.StatusCode != http.StatusGone {
			t.Fatalf("%v answered %d", c, r.StatusCode)
		}
	}
	if len(conns) != 0 {
		t.Fatal("a refused request created a connection")
	}
	writeG2RayBytes(t, server, "still alive")
	readG2RayBytes(t, stream, "still alive")
}

func TestG2RayXHTTPServerReleasesConnections(t *testing.T) {
	url, conns := startG2RayXHTTPServer(t)

	// The grace is minutes here, so only the announcement can end this one.
	openG2RayDownload(t, url, "closed")
	server := <-conns
	askG2RayServer(t, http.MethodPost, url, "closed", downlinkCloseHeader, "1")
	waitG2RayClosed(t, server, 20*time.Second)
	if _, err := server.Write([]byte("x")); err == nil {
		t.Fatal("a closed download accepted data")
	}

	setG2RayDuration(t, downlinkGrace, 300*time.Millisecond)
	_, _, cut := openG2RayDownload(t, url, "vanished")
	server = <-conns
	cut()
	if took := waitG2RayClosed(t, server, 20*time.Second); took < 200*time.Millisecond {
		t.Fatalf("a cut download was given up after %v", took)
	}
	if r, _ := askG2RayServer(t, http.MethodGet, url, "vanished", downlinkFromHeader, "0"); r.StatusCode != http.StatusGone {
		t.Fatalf("an expired download answered %d", r.StatusCode)
	}

	// After the end frame only a lost ending could still be asked for.
	setG2RayDuration(t, downlinkGrace, time.Hour)
	setG2RayDuration(t, downlinkEndGrace, 50*time.Millisecond)
	stream, _, _ := openG2RayDownload(t, url, "ended")
	server = <-conns
	expired := onlyG2RayDownlink(t, server).done
	_ = server.Close()
	if n, err := io.Copy(io.Discard, stream); n != 0 || err != nil {
		t.Fatalf("an empty download gave %d bytes and %v", n, err)
	}
	select {
	case <-expired:
	case <-time.After(20 * time.Second):
		t.Fatal("a finished download is kept for the full grace")
	}
}

// A canceled GET can reach the server after the one that replaced it.
func TestG2RayXHTTPLateRequestDoesNotEndTheDownload(t *testing.T) {
	for name, confirm := range map[string]bool{"unconfirmed": false, "confirmed": true} {
		t.Run(name, func(t *testing.T) {
			url, conns := startG2RayXHTTPServer(t)
			first, _, _ := openG2RayDownload(t, url, "late")
			server := <-conns
			writeG2RayBytes(t, server, "0123456789")
			readG2RayBytes(t, first, "0123456789")
			late, at, cancelLate := openG2RayDownload(t, url, "late", downlinkFromHeader, "4")
			if at != 4 {
				t.Fatalf("resumed at %d", at)
			}
			if confirm {
				// Hold the late GET at its start. Without the data it cannot move on,
				// however late its goroutine runs.
				session := onlyG2RayDownlink(t, server)
				session.mu.Lock()
				session.chunks, session.current.at, session.sent = nil, 4, 4
				session.mu.Unlock()
				askG2RayServer(t, http.MethodPost, url, "late", downlinkAckHeader, "10")
				_ = waitG2RayClosed(t, late, 20*time.Second)
			} else {
				cancelLate()
			}
			next, at, _ := openG2RayDownload(t, url, "late", downlinkFromHeader, "10")
			if at != 10 {
				t.Fatalf("continued at %d", at)
			}
			writeG2RayBytes(t, server, "rest")
			_ = server.Close()
			if rest, err := io.ReadAll(next); err != nil || string(rest) != "rest" {
				t.Fatalf("got %q, err=%v", rest, err)
			}
		})
	}
	// The position itself, without a network in between.
	d := newResumableDownlink(func() {})
	defer d.expire()
	writeG2RayBytes(t, d, "0123456789")
	a, _ := d.attach("0")
	if frame, _ := d.take(a, nil); string(frame) != "0123456789" {
		t.Fatalf("took %q", frame)
	}
	if _, ok := d.attach("4"); !ok {
		t.Fatal("a repeated range was refused")
	}
	if _, ok := d.attach("11"); ok {
		t.Fatal("bytes that never existed were promised")
	}
	if a, ok := d.attach("10"); !ok || a.at != 10 {
		t.Fatal("the late request took the client's position away")
	}
}

// A late GET moves the position back, which fills the backlog. The website must
// be allowed to go on as soon as the next GET continues at the end.
func TestG2RayXHTTPLateRequestDoesNotBlockTheWebsite(t *testing.T) {
	d := newResumableDownlink(func() {})
	defer d.expire()
	first, _ := d.attach("0")
	size := downlinkBacklog + maxDownlinkFrame
	go func() { _, _ = d.Write(make([]byte, size)) }()
	for first.at < int64(size) {
		_, _ = d.take(first, nil)
	}
	if _, ok := d.attach("0"); !ok {
		t.Fatal("the late GET was refused")
	}
	written := make(chan struct{})
	go func() { _, _ = d.Write([]byte("more")); close(written) }()
	time.Sleep(20 * time.Millisecond) // the write now waits for room
	if _, ok := d.attach(strconv.Itoa(size)); !ok {
		t.Fatal("the next GET was refused")
	}
	select {
	case <-written:
	case <-time.After(3 * time.Second):
		t.Fatal("the website is still blocked")
	}
}

func onlyG2RayDownlink(t *testing.T, server stat.Connection) *resumableDownlink {
	t.Helper()
	conn, ok := server.(*splitConn)
	if !ok {
		t.Fatalf("unexpected connection %T", server)
	}
	return conn.writer.(*resumableDownlink)
}

func TestG2RayXHTTPUnconfirmedDataIsLimited(t *testing.T) {
	url, conns := startG2RayXHTTPServer(t)
	stream, _, _ := openG2RayDownload(t, url, "s")
	server := <-conns
	total := make(chan int, 1)
	go func() {
		n, block := 0, make([]byte, 32<<10)
		for {
			written, err := server.Write(block)
			n += written
			if err != nil {
				total <- n
				return
			}
		}
	}()
	received := int64(0)
	block := make([]byte, 64<<10)
	for received < downlinkWindow {
		n, err := stream.Read(block)
		if received += int64(n); err != nil {
			t.Fatal(err)
		}
	}
	extra := make(chan int64, 1)
	go func() { n, _ := io.CopyN(io.Discard, stream, 1<<20); extra <- n }()
	select {
	case n := <-extra:
		t.Fatalf("%d bytes beyond the window were sent without a confirmation", n)
	case <-time.After(300 * time.Millisecond):
	}
	askG2RayServer(t, http.MethodPost, url, "s", downlinkAckHeader, strconv.FormatInt(received, 10))
	if n := <-extra; n != 1<<20 {
		t.Fatalf("only %d bytes followed a confirmation", n)
	}
	askG2RayServer(t, http.MethodPost, url, "s", downlinkCloseHeader, "1")
	if n := <-total; n > 2*downlinkWindow+2*downlinkBacklog {
		t.Fatalf("the server accepted %d bytes", n)
	}
}

func TestG2RayXHTTPResentUploadPacketsAreIgnored(t *testing.T) {
	queue := NewUploadQueue(30)
	for _, seq := range []uint64{1, 0, 0, 1, 2, 1} {
		if err := queue.Push(Packet{Seq: seq, Payload: []byte(strings.Repeat(strconv.Itoa(int(seq)), 3))}); err != nil {
			t.Fatal(err)
		}
	}
	one := make([]byte, 1)
	got := ""
	for len(got) < 9 {
		n, err := queue.Read(one)
		if err != nil {
			t.Fatal(err)
		}
		got += string(one[:n])
		// A copy that arrives while its original is only partly read.
		if err := queue.Push(Packet{Seq: uint64(one[0] - '0'), Payload: []byte("XXX")}); err != nil {
			t.Fatal(err)
		}
	}
	if got != "000111222" {
		t.Fatalf("the upload became %q", got)
	}
	// Packets that overtook a lost one wait for its copy.
	late := NewUploadQueue(4)
	late.waitForResent()
	go func() {
		for seq := uint64(200); seq > 0; seq-- {
			_ = late.Push(Packet{Seq: seq - 1, Payload: []byte{byte(seq - 1)}})
		}
	}()
	for want := 0; want < 200; {
		n, err := late.Read(one)
		if err != nil || (n == 1 && one[0] != byte(want)) {
			t.Fatalf("packet %d arrived as %d: %v", want, one[0], err)
		}
		want += n
	}
	var accepted acceptedPackets
	for seq := uint64(0); seq < 1000; seq++ {
		if number := seq ^ 7; !accepted.add(number) || accepted.add(number) {
			t.Fatalf("packet %d was misjudged", number)
		}
	}
	if len(accepted.above) != 0 || accepted.below != 1000 {
		t.Fatalf("%d numbers kept, below=%d", len(accepted.above), accepted.below)
	}
}

func TestG2RayXHTTPHeartbeatStopsWithStream(t *testing.T) {
	setG2RayDuration(t, downlinkHeartbeat, time.Millisecond)
	url, conns := startG2RayXHTTPServer(t)
	for i := 0; i < 40; i++ {
		_, _, cut := openG2RayDownload(t, url, strings.Repeat("s", i+1))
		server := <-conns
		if i%2 == 0 {
			_ = server.Close()
		} else {
			cut()
		}
	}
}

// An edge keeps spare connections. Closing one after a few seconds could hit the
// request that arrives at the same moment.
func TestG2RayXHTTPKeepsUnusedConnections(t *testing.T) {
	url, _ := startG2RayXHTTPServer(t)
	conn, err := gonet.Dial("tcp", strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the server ended an unused connection: %v", err)
	}
}
