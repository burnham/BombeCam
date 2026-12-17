package main

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	reONVIFUser    = regexp.MustCompile(`<wsse:Username>([^<]*)</wsse:Username>`)
	reONVIFDigest  = regexp.MustCompile(`<wsse:Password[^>]*>([^<]*)</wsse:Password>`)
	reONVIFNonce   = regexp.MustCompile(`<wsse:Nonce[^>]*>([^<]*)</wsse:Nonce>`)
	reONVIFCreated = regexp.MustCompile(`<wsu:Created>([^<]*)</wsu:Created>`)
)

// fakeONVIFCamera answers the five requests BombeCam sends and records the
// pan/tilt ones. Its clock runs one hour ahead to exercise the offset.
type fakeONVIFCamera struct {
	mu     sync.Mutex
	user   string
	pass   string
	events []string
	srv    *httptest.Server
}

func (f *fakeONVIFCamera) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *fakeONVIFCamera) signed(body string) bool {
	u, d, n, c := reONVIFUser.FindStringSubmatch(body), reONVIFDigest.FindStringSubmatch(body), reONVIFNonce.FindStringSubmatch(body), reONVIFCreated.FindStringSubmatch(body)
	if u == nil || d == nil || n == nil || c == nil || u[1] != f.user {
		return false
	}
	created, err := time.Parse("2006-01-02T15:04:05.000Z", c[1])
	if err != nil {
		return false
	}
	// like a real camera: the timestamp must be close to the camera's clock
	if diff := time.Until(created) - time.Hour; diff < -30*time.Second || diff > 30*time.Second {
		return false
	}
	nonce, err := base64.StdEncoding.DecodeString(n[1])
	if err != nil {
		return false
	}
	h := sha1.New()
	h.Write(nonce)
	h.Write([]byte(c[1]))
	h.Write([]byte(f.pass))
	return base64.StdEncoding.EncodeToString(h.Sum(nil)) == d[1]
}

func newFakeONVIFCamera(t *testing.T, user, pass string) (*fakeONVIFCamera, string, int) {
	t.Helper()
	f := &fakeONVIFCamera{user: user, pass: pass}
	envelope := func(body string) string {
		return `<?xml version="1.0"?><SOAP-ENV:Envelope xmlns:SOAP-ENV="http://www.w3.org/2003/05/soap-envelope" xmlns:tt="http://www.onvif.org/ver10/schema" xmlns:tds="http://www.onvif.org/ver10/device/wsdl" xmlns:trt="http://www.onvif.org/ver10/media/wsdl" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl"><SOAP-ENV:Body>` + body + `</SOAP-ENV:Body></SOAP-ENV:Envelope>`
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "application/soap+xml")
		if strings.Contains(body, "GetSystemDateAndTime") {
			now := time.Now().UTC().Add(time.Hour)
			io.WriteString(w, envelope(`<tds:GetSystemDateAndTimeResponse><tds:SystemDateAndTime><tt:UTCDateTime><tt:Time><tt:Hour>`+
				now.Format("15")+`</tt:Hour><tt:Minute>`+now.Format("4")+`</tt:Minute><tt:Second>`+now.Format("5")+`</tt:Second></tt:Time><tt:Date><tt:Year>`+
				now.Format("2006")+`</tt:Year><tt:Month>`+now.Format("1")+`</tt:Month><tt:Day>`+now.Format("2")+`</tt:Day></tt:Date></tt:UTCDateTime></tds:SystemDateAndTime></tds:GetSystemDateAndTimeResponse>`))
			return
		}
		if !f.signed(body) {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, envelope(`<SOAP-ENV:Fault><SOAP-ENV:Code><SOAP-ENV:Value>SOAP-ENV:Sender</SOAP-ENV:Value><SOAP-ENV:Subcode><SOAP-ENV:Value>ter:NotAuthorized</SOAP-ENV:Value></SOAP-ENV:Subcode></SOAP-ENV:Code><SOAP-ENV:Reason><SOAP-ENV:Text xml:lang="en">Sender not Authorized</SOAP-ENV:Text></SOAP-ENV:Reason></SOAP-ENV:Fault>`))
			return
		}
		switch {
		case strings.Contains(body, "GetCapabilities"):
			// a camera reports its own address; BombeCam must keep using ours
			io.WriteString(w, envelope(`<tds:GetCapabilitiesResponse><tds:Capabilities><tt:Media><tt:XAddr>http://10.99.99.99:2020/onvif/media</tt:XAddr></tt:Media><tt:PTZ><tt:XAddr>http://10.99.99.99:2020/onvif/ptz</tt:XAddr></tt:PTZ></tds:Capabilities></tds:GetCapabilitiesResponse>`))
		case strings.Contains(body, "GetProfiles"):
			if r.URL.Path != "/onvif/media" {
				http.NotFound(w, r)
				return
			}
			io.WriteString(w, envelope(`<trt:GetProfilesResponse><trt:Profiles token="fixed"><tt:Name>x</tt:Name></trt:Profiles><trt:Profiles token="profile_1"><tt:Name>main</tt:Name><tt:PTZConfiguration token="ptz_1"/></trt:Profiles></trt:GetProfilesResponse>`))
		case strings.Contains(body, "ContinuousMove"):
			m := regexp.MustCompile(`<tptz:ProfileToken>([^<]*)</tptz:ProfileToken>.*x="([^"]*)" y="([^"]*)"`).FindStringSubmatch(body)
			f.mu.Lock()
			if m != nil && r.URL.Path == "/onvif/ptz" {
				f.events = append(f.events, "move "+m[1]+" "+m[2]+" "+m[3])
			} else {
				f.events = append(f.events, "bad move")
			}
			f.mu.Unlock()
			io.WriteString(w, envelope(`<tptz:ContinuousMoveResponse/>`))
		case strings.Contains(body, "<tptz:Stop"):
			f.mu.Lock()
			f.events = append(f.events, "stop")
			f.mu.Unlock()
			io.WriteString(w, envelope(`<tptz:StopResponse/>`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	addr := f.srv.Listener.Addr().(*net.TCPAddr)
	return f, "127.0.0.1", addr.Port
}

func waitForEvents(f *fakeONVIFCamera, n int) []string {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ev := f.log(); len(ev) >= n {
			return ev
		}
		time.Sleep(10 * time.Millisecond)
	}
	return f.log()
}

func TestONVIFMove_PulseThenStop(t *testing.T) {
	cam, host, port := newFakeONVIFCamera(t, "viewer", "s3cret & <pass>")
	c := newONVIFClient(host, port, "viewer", "s3cret & <pass>")
	ctx := context.Background()

	if err := c.Move(ctx, 1, 60*time.Millisecond); err != nil {
		t.Fatalf("move left: %v", err)
	}
	ev := waitForEvents(cam, 2)
	if len(ev) != 2 || ev[0] != "move profile_1 -0.50 0.00" || ev[1] != "stop" {
		t.Fatalf("events = %v, want a move on the pan/tilt profile and one stop", ev)
	}

	// Holding an arrow: a second pulse before the first ends. The first
	// pulse's stop must not cut the second one short.
	if err := c.Move(ctx, 3, 150*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if err := c.Move(ctx, 3, 400*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if ev := cam.log(); len(ev) != 4 || ev[2] != "move profile_1 0.00 0.50" || ev[3] != "move profile_1 0.00 0.50" {
		t.Fatalf("events while holding = %v, want two moves and no stop yet", ev)
	}

	// Releasing sends a stop at once, and the pending pulse adds no other.
	if err := c.Move(ctx, 0, 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(350 * time.Millisecond)
	if ev := cam.log(); len(ev) != 5 || ev[4] != "stop" {
		t.Fatalf("events after release = %v, want exactly one more stop", ev)
	}
}

func TestONVIFMove_WrongPassword(t *testing.T) {
	_, host, port := newFakeONVIFCamera(t, "viewer", "right")
	c := newONVIFClient(host, port, "viewer", "wrong")
	if err := c.Move(context.Background(), 2, 50*time.Millisecond); err != errONVIFUnauthorized {
		t.Fatalf("err = %v, want errONVIFUnauthorized", err)
	}
}

func TestONVIFMove_NoPanTilt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<Envelope><Body><GetCapabilitiesResponse><Capabilities><Media><XAddr>http://x/onvif/media</XAddr></Media></Capabilities></GetCapabilitiesResponse></Body></Envelope>`)
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	c := newONVIFClient("127.0.0.1", addr.Port, "u", "p")
	err := c.Move(context.Background(), 1, 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "pan/tilt") {
		t.Fatalf("err = %v, want a no pan/tilt error", err)
	}
}

func TestONVIFVelocity(t *testing.T) {
	for dir, want := range map[int][2]float64{1: {-0.5, 0}, 2: {0.5, 0}, 3: {0, 0.5}, 4: {0, -0.5}} {
		x, y, ok := onvifVelocity(dir)
		if !ok || x != want[0] || y != want[1] {
			t.Errorf("dir %d = %v %v %v", dir, x, y, ok)
		}
	}
	if _, _, ok := onvifVelocity(0); ok {
		t.Error("dir 0 is a stop, not a move")
	}
}
