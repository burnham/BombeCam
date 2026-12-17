package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Fever-r/BombeCam/pkg/bridge"
	"github.com/Fever-r/BombeCam/pkg/profile"
)

const testSDP = "v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\ns=Session\r\nt=0 0\r\n" +
	"m=video 0 RTP/AVP 96\r\na=rtpmap:96 H265/90000\r\n" +
	"m=audio 0 RTP/AVP 8\r\na=rtpmap:8 PCMA/8000\r\n"

// fakeRTSPCamera answers DESCRIBE like a camera with digest sign-in.
func fakeRTSPCamera(t *testing.T, user, pass, path string) (host string, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					f := strings.Fields(line)
					if len(f) < 3 {
						return
					}
					uri, cseq, auth := f[1], "0", ""
					for {
						h, err := br.ReadString('\n')
						if err != nil {
							return
						}
						h = strings.TrimRight(h, "\r\n")
						if h == "" {
							break
						}
						k, v, _ := strings.Cut(h, ":")
						switch strings.ToLower(k) {
						case "cseq":
							cseq = strings.TrimSpace(v)
						case "authorization":
							auth = strings.TrimSpace(v)
						}
					}
					want := rtspAuthorization([]string{`Digest realm="cam", nonce="abc123"`}, "DESCRIBE", uri, user, pass)
					switch {
					case auth != want:
						io.WriteString(c, "RTSP/1.0 401 Unauthorized\r\nCSeq: "+cseq+"\r\nWWW-Authenticate: Basic realm=\"cam\"\r\nWWW-Authenticate: Digest realm=\"cam\", nonce=\"abc123\"\r\n\r\n")
					case !strings.HasSuffix(uri, path):
						io.WriteString(c, "RTSP/1.0 404 Not Found\r\nCSeq: "+cseq+"\r\n\r\n")
					default:
						io.WriteString(c, "RTSP/1.0 200 OK\r\nCSeq: "+cseq+"\r\nContent-Type: application/sdp\r\nContent-Length: "+strconv.Itoa(len(testSDP))+"\r\n\r\n"+testSDP)
					}
				}
			}(conn)
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port
}

func TestProbeRTSP_SignsInAndReadsCodecs(t *testing.T) {
	host, port := fakeRTSPCamera(t, "viewer", "s3cret-pass", "/stream1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := probeRTSP(ctx, rtspTarget{Host: host, Port: port, Path: "/stream1", Username: "viewer", Password: "s3cret-pass"})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if res.VideoCodec != "H265" || res.AudioCodec != "PCMA" {
		t.Fatalf("codecs = %q / %q, want H265 / PCMA", res.VideoCodec, res.AudioCodec)
	}

	if _, err := probeRTSP(ctx, rtspTarget{Host: host, Port: port, Path: "/stream1", Username: "viewer", Password: "wrong"}); err != errRTSPUnauthorized {
		t.Fatalf("wrong password: err = %v, want errRTSPUnauthorized", err)
	}
	if _, err := probeRTSP(ctx, rtspTarget{Host: host, Port: port, Path: "/stream1"}); err != errRTSPUnauthorized {
		t.Fatalf("no user: err = %v, want errRTSPUnauthorized", err)
	}
	if _, err := probeRTSP(ctx, rtspTarget{Host: host, Port: port, Path: "/nothing", Username: "viewer", Password: "s3cret-pass"}); err != errRTSPNotFound {
		t.Fatalf("wrong path: err = %v, want errRTSPNotFound", err)
	}
}

func TestProbeRTSP_ClosedPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	_, err = probeRTSP(context.Background(), rtspTarget{Host: "127.0.0.1", Port: port, Path: "/stream1"})
	if err == nil || err == errRTSPUnauthorized || err == errRTSPNotFound {
		t.Fatalf("closed port: err = %v, want a plain unreachable error", err)
	}
}

func TestRTSPTarget_URLs(t *testing.T) {
	tg := rtspTarget{Host: "192.168.0.50", Port: 554, Path: "/stream1", Username: "cam user", Password: "p@ss:w/rd"}
	if got := tg.requestURL(); got != "rtsp://192.168.0.50:554/stream1" {
		t.Fatalf("requestURL = %q", got)
	}
	src := tg.sourceURL()
	if !strings.HasPrefix(src, "rtsp://cam%20user:") || !strings.HasSuffix(src, "@192.168.0.50:554/stream1") {
		t.Fatalf("sourceURL = %q", src)
	}
	if strings.Contains(src, "p@ss") {
		t.Fatalf("the password must be escaped in the source URL: %q", src)
	}
}

func TestParseSDPCodecs(t *testing.T) {
	res := parseSDPCodecs("m=video 0 RTP/AVP 96\na=rtpmap:96 H264/90000\nm=audio 0 RTP/AVP 0\n")
	if res.VideoCodec != "H264" || res.AudioCodec != "PCMU" {
		t.Fatalf("got %+v", res)
	}
	if res := parseSDPCodecs("m=video 0 RTP/AVP 96\na=rtpmap:96 H264/90000\n"); res.AudioCodec != "" {
		t.Fatalf("no audio expected, got %q", res.AudioCodec)
	}
}

func TestCodecsFromTracks(t *testing.T) {
	v, a := codecsFromTracks([]string{"H265", "G711"})
	if v != "h265" || a != "g711" {
		t.Fatalf("got %q %q", v, a)
	}
	v, a = codecsFromTracks([]string{"H264", "MPEG-4 Audio"})
	if v != "h264" || a != "aac" {
		t.Fatalf("got %q %q", v, a)
	}
}

func TestNormalizeLocalCameraRequest(t *testing.T) {
	ok := localCameraRequest{Name: " Garden ", Host: " 192.168.0.146 ", Username: "viewer", Password: "abcdef"}
	if err := normalizeLocalCameraRequest(&ok); err != nil {
		t.Fatalf("valid request refused: %v", err)
	}
	if ok.Name != "Garden" || ok.Host != "192.168.0.146" || ok.RTSPPort != 554 || ok.Path != "/stream1" {
		t.Fatalf("defaults not applied: %+v", ok)
	}
	bad := []localCameraRequest{
		{Name: "", Host: "192.168.0.2"},
		{Name: "x", Host: ""},
		{Name: "x", Host: "rtsp://192.168.0.2/stream1"},
		{Name: "x", Host: "user@192.168.0.2"},
		{Name: "x", Host: "192.168.0.2/stream1"},
		{Name: "x", Host: "192.168.0.2", RTSPPort: 70000},
		{Name: "x", Host: "192.168.0.2", ONVIFPort: -1},
		{Name: "x", Host: "192.168.0.2", Path: "/a b"},
		{Name: "x", Host: "192.168.0.2", Password: "only-a-password"},
		{Name: "x", Host: "192.168.0.2", Username: "u", Password: "line\nbreak"},
	}
	for i, req := range bad {
		if err := normalizeLocalCameraRequest(&req); err == nil {
			t.Errorf("case %d accepted: %+v", i, req)
		}
	}
	host := localCameraRequest{Name: "x", Host: "camera.lan", Path: "stream2"}
	if err := normalizeLocalCameraRequest(&host); err != nil || host.Path != "/stream2" {
		t.Fatalf("hostname or bare path refused: %v %+v", err, host)
	}
}

func TestLocalStreamName_AvoidsEveryOtherCamera(t *testing.T) {
	p := &profile.Profile{
		Cameras: map[string]profile.CameraProfile{
			"0123456789abcdef0123456789abcdef": {StreamConfig: profile.CameraStreamConfig{RTSPPath: "garden"}},
		},
		LocalCameras: map[string]profile.LocalCamera{"local-aaaaaaaaaa": {StreamName: "garden_2"}},
	}
	if got := localStreamName(p, "Garden"); got != "garden_3" {
		t.Fatalf("got %q, want garden_3", got)
	}
	if got := localStreamName(p, "all"); got != "cam_all" {
		t.Fatalf("reserved name: got %q", got)
	}
	// and an Osaio camera named later does not take a local camera's name
	p.Cameras["fedcba9876543210fedcba9876543210"] = profile.CameraProfile{Name: "Garden 2"}
	assignStreamNames(p)
	if got := p.Cameras["fedcba9876543210fedcba9876543210"].StreamConfig.RTSPPath; got == "garden_2" || got == "" {
		t.Fatalf("Osaio camera got the stream name %q", got)
	}
	if names := streamNamesOf(p); names["local-aaaaaaaaaa"] != "garden_2" {
		t.Fatalf("local camera missing from the stream names: %v", names)
	}
}

func newLocalTestManager(t *testing.T) (*StreamManager, profile.ProfileManager) {
	t.Helper()
	sm := NewStreamManager(nil, "rtsp://127.0.0.1:8554", "http://127.0.0.1:8888", nil, false, "")
	pm := profile.NewManager(filepath.Join(t.TempDir(), "p.enc"), []byte("01234567890123456789012345678901"))
	return sm, pm
}

func postLocalCamera(t *testing.T, sm *StreamManager, pm profile.ProfileManager, body map[string]any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/cameras/local", bytes.NewReader(raw))
	handleLocalCameras(rec, req, sm, pm)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestLocalCameraAdd_SavesPasswordEncryptedOnly(t *testing.T) {
	sm, pm := newLocalTestManager(t)
	orig := probeLocalCamera
	t.Cleanup(func() { probeLocalCamera = orig })
	var probed rtspTarget
	probeLocalCamera = func(_ context.Context, tg rtspTarget) (rtspProbeResult, error) {
		probed = tg
		return rtspProbeResult{VideoCodec: "H265", AudioCodec: "PCMA"}, nil
	}

	rec, out := postLocalCamera(t, sm, pm, map[string]any{
		"name": "Garden", "host": "192.168.0.146", "username": "viewer", "password": "s3cret-pass", "onvif_port": 2020,
	})
	if rec.Code != http.StatusOK || out["ok"] != true {
		t.Fatalf("add failed: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "s3cret-pass") {
		t.Fatal("the answer carries the camera password")
	}
	if probed.Port != 554 || probed.Path != "/stream1" || probed.Password != "s3cret-pass" {
		t.Fatalf("probe got %+v", probed)
	}
	cam := out["camera"].(map[string]any)
	id := cam["id"].(string)
	if !isLocalCameraID(id) || cam["stream_name"] != "garden" || cam["has_password"] != true {
		t.Fatalf("camera view = %v", cam)
	}

	// in the manager, with pan/tilt, and reported as a local camera
	mc, ok := sm.GetCamera(id)
	if !ok || !mc.IsLocal() || !mc.localPTZ() {
		t.Fatalf("camera not in the stream manager as a local pan/tilt camera")
	}
	if sm.IsStopped(id) {
		t.Fatal("a new local camera must not count as stopped")
	}
	cams, _ := collectIntegrationCameras(sm, httptest.NewRequest(http.MethodGet, "/", nil), "")
	if len(cams) != 1 || !cams[0].Local || !cams[0].PTZ || cams[0].VideoCodec != "h265" || cams[0].StreamName != "garden" {
		t.Fatalf("integration view = %+v", cams)
	}

	// saved, and read back by a fresh manager with the password intact
	prof := pm.GetProfile()
	saved, ok := prof.LocalCameras[id]
	if !ok || saved.Password.Expose() != "s3cret-pass" || saved.ONVIFPort != 2020 {
		t.Fatalf("saved camera = %+v", saved)
	}
	public, _ := json.Marshal(prof)
	if strings.Contains(string(public), "s3cret-pass") {
		t.Fatal("the profile's public JSON carries the camera password")
	}

	// the same stream twice is refused
	if rec, out := postLocalCamera(t, sm, pm, map[string]any{"name": "Again", "host": "192.168.0.146", "username": "viewer", "password": "s3cret-pass"}); rec.Code != http.StatusConflict || out["error"] != "already_added" {
		t.Fatalf("duplicate: %d %v", rec.Code, out)
	}

	// an Osaio enrollment never removes it
	if _, err := sm.Enroll([]string{"osaio-cam"}, []bridge.Device{{UUID: "osaio-cam", Name: "Hall"}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := sm.GetCamera(id); !ok {
		t.Fatal("enrolling an Osaio camera removed the local camera")
	}
	sm.Unenroll("osaio-cam")

	// removing it deletes it from the profile and the manager
	del := httptest.NewRecorder()
	handleCameraRemove(del, httptest.NewRequest(http.MethodDelete, "/api/v1/cameras/"+id, nil), id, sm, pm)
	if del.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", del.Code, del.Body.String())
	}
	if _, ok := sm.GetCamera(id); ok {
		t.Fatal("removed camera is still in the stream manager")
	}
	if _, ok := pm.GetProfile().LocalCameras[id]; ok {
		t.Fatal("removed camera is still in the profile")
	}
}

func TestLocalCameraAdd_ProbeFailures(t *testing.T) {
	sm, pm := newLocalTestManager(t)
	orig := probeLocalCamera
	t.Cleanup(func() { probeLocalCamera = orig })
	body := map[string]any{"name": "Garden", "host": "192.168.0.146", "username": "viewer", "password": "abcdef"}

	probeLocalCamera = func(context.Context, rtspTarget) (rtspProbeResult, error) {
		return rtspProbeResult{}, errRTSPUnauthorized
	}
	if rec, out := postLocalCamera(t, sm, pm, body); rec.Code != http.StatusBadRequest || out["error"] != "wrong_credentials" {
		t.Fatalf("wrong password: %d %v", rec.Code, out)
	}
	body["skip_check"] = true
	if rec, out := postLocalCamera(t, sm, pm, body); rec.Code != http.StatusBadRequest || out["error"] != "wrong_credentials" {
		t.Fatalf("a refused password must never be saved, even with skip_check: %d %v", rec.Code, out)
	}
	delete(body, "skip_check")

	probeLocalCamera = func(context.Context, rtspTarget) (rtspProbeResult, error) {
		return rtspProbeResult{}, io.ErrUnexpectedEOF
	}
	if rec, out := postLocalCamera(t, sm, pm, body); rec.Code != http.StatusBadRequest || out["error"] != "unreachable" || out["can_skip"] != true {
		t.Fatalf("unreachable: %d %v", rec.Code, out)
	}
	if sm.CameraCount() != 0 {
		t.Fatal("a camera that failed the check was added")
	}
	body["skip_check"] = true
	if rec, out := postLocalCamera(t, sm, pm, body); rec.Code != http.StatusOK || out["checked"] != false {
		t.Fatalf("skip_check: %d %v", rec.Code, out)
	}
}

func TestSyncLocalCameras_FollowsTheProfile(t *testing.T) {
	sm, pm := newLocalTestManager(t)
	ctx := context.Background()
	if _, err := pm.Update(ctx, func(p *profile.Profile) error {
		p.LocalCameras = map[string]profile.LocalCamera{
			"local-0000000001": {ID: "local-0000000001", Name: "Garden", Host: "192.168.0.146", RTSPPort: 554, Path: "/stream1", Username: "u", Password: "pw-one"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	syncLocalCameras(pm, sm)
	mc, ok := sm.GetCamera("local-0000000001")
	if !ok || mc.Name != "Garden" || mc.IP != "192.168.0.146" {
		t.Fatalf("camera not restored from the profile: %+v", mc)
	}

	// stop and start keep it, and report it stopped in between
	sm.StopStreaming()
	if !sm.IsStopped("local-0000000001") {
		t.Fatal("StopStreaming did not stop the local camera")
	}
	if n := sm.StartStreaming(); n != 1 || sm.IsStopped("local-0000000001") {
		t.Fatalf("StartStreaming started %d, stopped=%v", n, sm.IsStopped("local-0000000001"))
	}

	// a changed password reaches the running camera
	if _, err := pm.Update(ctx, func(p *profile.Profile) error {
		c := p.LocalCameras["local-0000000001"]
		c.Password = "pw-two"
		p.LocalCameras["local-0000000001"] = c
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	syncLocalCameras(pm, sm)
	if got := mc.Local.target.Password; got != "pw-two" {
		t.Fatalf("password not updated: %q", got)
	}

	if _, err := pm.Update(ctx, func(p *profile.Profile) error { delete(p.LocalCameras, "local-0000000001"); return nil }); err != nil {
		t.Fatal(err)
	}
	syncLocalCameras(pm, sm)
	if _, ok := sm.GetCamera("local-0000000001"); ok {
		t.Fatal("camera deleted from the profile is still in the manager")
	}
}

// fakeMediaMTX is the part of MediaMTX's API BombeCam uses for paths.
type fakeMediaMTX struct {
	mu    sync.Mutex
	paths map[string]map[string]any
	ready map[string][]string
	calls []string
}

func newFakeMediaMTX(t *testing.T) (*fakeMediaMTX, string) {
	t.Helper()
	f := &fakeMediaMTX{paths: map[string]map[string]any{}, ready: map[string][]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		p := r.URL.Path
		switch {
		case p == "/v3/config/paths/list":
			items := []map[string]any{}
			for name, cfg := range f.paths {
				items = append(items, map[string]any{"name": name, "source": cfg["source"], "sourceOnDemand": cfg["sourceOnDemand"]})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case p == "/v3/paths/list":
			items := []map[string]any{}
			for name, tracks := range f.ready {
				items = append(items, map[string]any{"name": name, "ready": true, "tracks": tracks})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case strings.HasPrefix(p, "/v3/config/paths/add/"), strings.HasPrefix(p, "/v3/config/paths/patch/"):
			name := p[strings.LastIndex(p, "/")+1:]
			var cfg map[string]any
			_ = json.NewDecoder(r.Body).Decode(&cfg)
			f.paths[name] = cfg
			f.calls = append(f.calls, r.Method+" "+name)
		case strings.HasPrefix(p, "/v3/config/paths/delete/"):
			name := p[strings.LastIndex(p, "/")+1:]
			delete(f.paths, name)
			f.calls = append(f.calls, "DELETE "+name)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func TestSyncLocalSources_KeepsMediaMTXInStep(t *testing.T) {
	sm, _ := newLocalTestManager(t)
	fake, api := newFakeMediaMTX(t)
	// paths BombeCam must leave alone: an Osaio alias and the user's own
	fake.paths["garden"] = map[string]any{"source": "rtsp://127.0.0.1:8554/local-0000000001", "sourceOnDemand": true}
	fake.paths["my_own"] = map[string]any{"source": "rtsp://10.0.0.9/x", "sourceOnDemand": false}
	// a local camera that was removed while BombeCam was closed
	fake.paths["local-00000000ff"] = map[string]any{"source": "rtsp://old", "sourceOnDemand": false}

	sm.upsertLocalCamera(profile.LocalCamera{ID: "local-0000000001", Name: "Garden", Host: "192.168.0.146", RTSPPort: 554, Path: "/stream1", Username: "viewer", Password: "s3cret"})
	if err := syncLocalSources(api, sm); err != nil {
		t.Fatal(err)
	}
	cfg := fake.paths["local-0000000001"]
	if cfg == nil || cfg["source"] != "rtsp://viewer:s3cret@192.168.0.146:554/stream1" || cfg["sourceOnDemand"] != false || cfg["rtspTransport"] != "tcp" {
		t.Fatalf("source path = %v", cfg)
	}
	if _, ok := fake.paths["local-00000000ff"]; ok {
		t.Fatal("the path of a removed local camera was kept")
	}
	if fake.paths["garden"] == nil || fake.paths["my_own"] == nil {
		t.Fatalf("paths that are not local cameras were touched: %v", fake.paths)
	}

	// nothing to do the second time
	fake.calls = nil
	if err := syncLocalSources(api, sm); err != nil || len(fake.calls) != 0 {
		t.Fatalf("second sync changed something: %v %v", err, fake.calls)
	}

	// live in MediaMTX -> streaming, with its codecs
	fake.ready["local-0000000001"] = []string{"H265", "G711"}
	if err := syncLocalSources(api, sm); err != nil {
		t.Fatal(err)
	}
	mc, _ := sm.GetCamera("local-0000000001")
	if !mc.Streaming || mc.Local.videoCodec != "h265" || mc.Local.audioCodec != "g711" {
		t.Fatalf("state not read from MediaMTX: streaming=%v %q %q", mc.Streaming, mc.Local.videoCodec, mc.Local.audioCodec)
	}
	if sm.ActiveStreamCount() != 1 {
		t.Fatalf("ActiveStreamCount = %d", sm.ActiveStreamCount())
	}

	// a new password is patched in; a stopped camera is taken out
	sm.upsertLocalCamera(profile.LocalCamera{ID: "local-0000000001", Name: "Garden", Host: "192.168.0.146", RTSPPort: 554, Path: "/stream1", Username: "viewer", Password: "changed"})
	if err := syncLocalSources(api, sm); err != nil {
		t.Fatal(err)
	}
	if got := fake.paths["local-0000000001"]["source"]; got != "rtsp://viewer:changed@192.168.0.146:554/stream1" {
		t.Fatalf("source not patched: %v", got)
	}
	sm.StopStreaming()
	if err := syncLocalSources(api, sm); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.paths["local-0000000001"]; ok {
		t.Fatal("a stopped local camera is still read by MediaMTX")
	}
}

func TestScrubSecret(t *testing.T) {
	src := rtspTarget{Host: "h", Port: 554, Path: "/x", Username: "u", Password: "p@ss word"}.sourceURL()
	msg := scrubSecret("bad source "+src+" and p@ss word", "p@ss word")
	if strings.Contains(msg, "p@ss word") || strings.Contains(msg, "p%40ss") {
		t.Fatalf("secret left in %q", msg)
	}
}
