package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Fever-r/BombeCam/internal/mediamtx"
	"github.com/Fever-r/BombeCam/pkg/profile"
)

// Local cameras: cameras BombeCam reads straight from the home network over
// RTSP with the camera's own user and password (a TP-Link Tapo with its
// "Camera Account", or any RTSP camera). No vendor account and no internet
// are involved: MediaMTX pulls the stream and every viewer, the mosaic and
// the NVR addresses work as for an Osaio camera. Pan/tilt goes over ONVIF
// when the camera offers it.
//
// They live in the profile's LocalCameras, apart from the Osaio cameras, and
// in the StreamManager as a ManagedCamera with Local set and no runner.

const (
	localCameraIDPrefix = "local-"
	localCameraModel    = "Local camera (RTSP)"
	localTransport      = "Local (RTSP)"
	maxLocalCameras     = 16
)

var localHostValid = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// localCameraRuntime is what a local camera needs while BombeCam runs.
type localCameraRuntime struct {
	target     rtspTarget
	onvif      *onvifClient // nil when the camera has no ONVIF port
	videoCodec string
	audioCodec string
}

func isLocalCameraID(id string) bool { return strings.HasPrefix(id, localCameraIDPrefix) }

func newLocalCameraID() (string, error) {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return localCameraIDPrefix + hex.EncodeToString(b), nil
}

func localTarget(c profile.LocalCamera) rtspTarget {
	return rtspTarget{Host: c.Host, Port: c.RTSPPort, Path: c.Path, Username: c.Username, Password: c.Password.Expose()}
}

// IsLocal reports whether the camera is read over RTSP on the home network.
func (mc *ManagedCamera) IsLocal() bool {
	mc.mu.RLock()
	defer mc.mu.RUnlock()
	return mc.Local != nil
}

// localPTZ reports whether a local camera has pan/tilt set up.
func (mc *ManagedCamera) localPTZ() bool {
	mc.mu.RLock()
	defer mc.mu.RUnlock()
	return mc.Local != nil && mc.Local.onvif != nil
}

// upsertLocalCamera adds a local camera to the manager or updates it.
func (sm *StreamManager) upsertLocalCamera(c profile.LocalCamera) {
	target := localTarget(c)
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if mc, ok := sm.cameras[c.ID]; ok {
		mc.mu.Lock()
		defer mc.mu.Unlock()
		mc.Name = c.Name
		if mc.Local == nil {
			return // an Osaio camera with that ID: leave it alone
		}
		onvifPort := 0
		if mc.Local.onvif != nil {
			onvifPort = mc.Local.onvif.port
		}
		if mc.Local.target != target || onvifPort != c.ONVIFPort {
			mc.Local = newLocalRuntime(c, mc.Local)
		}
		return
	}
	publishBase := sm.publishRTSPBaseLocked()
	ip := ""
	if net.ParseIP(c.Host) != nil {
		ip = c.Host
	}
	sm.cameras[c.ID] = &ManagedCamera{
		UUID:             c.ID,
		Name:             c.Name,
		Model:            localCameraModel,
		IP:               ip,
		RTSPBase:         publishBase,
		PublishRTSPBase:  publishBase,
		ConsumerRTSPBase: sm.consumerRTSPBase,
		HLSBase:          sm.hlsBase,
		ConsumerHLSBase:  sm.consumerHLSBase,
		Session:          NewCameraSession(c.ID, c.Name, false),
		// Not nil while the camera runs: IsStopped and StopStreaming use it.
		CancelStream: func() {},
		Transport:    localTransport,
		Freshness:    time.Now().UTC(),
		Local:        newLocalRuntime(c, nil),
		sm:           sm,
	}
}

func newLocalRuntime(c profile.LocalCamera, prev *localCameraRuntime) *localCameraRuntime {
	rt := &localCameraRuntime{target: localTarget(c)}
	if c.ONVIFPort > 0 {
		rt.onvif = newONVIFClient(c.Host, c.ONVIFPort, c.Username, c.Password.Expose())
	}
	if prev != nil {
		rt.videoCodec, rt.audioCodec = prev.videoCodec, prev.audioCodec
	}
	return rt
}

// syncLocalCameras makes the manager's local cameras match the profile.
func syncLocalCameras(pm profile.ProfileManager, sm *StreamManager) {
	if pm == nil || sm == nil {
		return
	}
	want := map[string]bool{}
	if prof := pm.GetProfile(); prof != nil {
		for id, c := range prof.LocalCameras {
			if !isLocalCameraID(id) {
				continue
			}
			c.ID = id
			want[id] = true
			sm.upsertLocalCamera(c)
		}
	}
	for _, mc := range sm.GetAllCameras() {
		if mc.IsLocal() && !want[mc.UUID] {
			sm.Unenroll(mc.UUID)
		}
	}
}

// localSourceConfig is the MediaMTX path of a local camera: always
// connected, like the Osaio cameras, so the viewer's "ready" check, the
// snapshots and an NVR all find it live.
func localSourceConfig(source string) map[string]any {
	return map[string]any{"source": source, "sourceOnDemand": false, "rtspTransport": "tcp"}
}

// scrubSecret removes a password from a message before it is logged.
func scrubSecret(msg, secret string) string {
	if secret == "" {
		return msg
	}
	msg = strings.ReplaceAll(msg, secret, "***")
	// as it appears inside a source URL
	escaped := strings.TrimPrefix(url.UserPassword("", secret).String(), ":")
	return strings.ReplaceAll(msg, escaped, "***")
}

// syncLocalSources makes MediaMTX read every running local camera, removes
// the paths of cameras that are gone or stopped, and notes which are live.
func syncLocalSources(apiBase string, sm *StreamManager) error {
	have, err := mediamtx.ListConfigPaths(apiBase)
	if err != nil {
		return err
	}
	existing := map[string]mediamtx.ConfigPath{}
	for _, p := range have {
		existing[p.Name] = p
	}
	type wanted struct{ source, secret string }
	want := map[string]wanted{}
	var locals []*ManagedCamera
	for _, mc := range sm.GetAllCameras() {
		mc.mu.RLock()
		rt := mc.Local
		mc.mu.RUnlock()
		if rt == nil {
			continue
		}
		locals = append(locals, mc)
		if !sm.IsStopped(mc.UUID) {
			want[mc.UUID] = wanted{rt.target.sourceURL(), rt.target.Password}
		}
	}
	var errs []string
	for name, w := range want {
		p, ok := existing[name]
		switch {
		case !ok:
			if err := mediamtx.AddConfigPath(apiBase, name, localSourceConfig(w.source)); err != nil {
				errs = append(errs, scrubSecret(err.Error(), w.secret))
			} else {
				fmt.Printf("[local] reading camera %s from the home network\n", name)
			}
		case p.Source != w.source || p.SourceOnDemand:
			if err := mediamtx.PatchConfigPath(apiBase, name, localSourceConfig(w.source)); err != nil {
				errs = append(errs, scrubSecret(err.Error(), w.secret))
			}
		}
	}
	for _, p := range have {
		if _, ok := want[p.Name]; !ok && isLocalCameraID(p.Name) {
			if err := mediamtx.DeleteConfigPath(apiBase, p.Name); err != nil {
				errs = append(errs, err.Error())
			}
		}
	}
	for _, mc := range locals {
		refreshLocalState(apiBase, mc)
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// codecsFromTracks maps MediaMTX's track names to the short names the
// stream description uses.
func codecsFromTracks(tracks []string) (video, audio string) {
	for _, t := range tracks {
		l := strings.ToLower(t)
		switch {
		case video == "" && strings.Contains(l, "264"):
			video = "h264"
		case video == "" && strings.Contains(l, "265"):
			video = "h265"
		case video == "" && (strings.Contains(l, "jpeg") || strings.Contains(l, "vp8") || strings.Contains(l, "vp9") || strings.Contains(l, "av1")):
			video = l
		case audio == "" && strings.Contains(l, "g711"):
			audio = "g711"
		case audio == "" && (strings.Contains(l, "mpeg-4 audio") || strings.Contains(l, "aac")):
			audio = "aac"
		case audio == "" && strings.Contains(l, "opus"):
			audio = "opus"
		case audio == "" && (strings.Contains(l, "g722") || strings.Contains(l, "g726") || strings.Contains(l, "lpcm")):
			audio = l
		}
	}
	return video, audio
}

// refreshLocalState asks MediaMTX whether a local camera's stream is live
// and records it. It returns the path's state for the caller.
func refreshLocalState(apiBase string, mc *ManagedCamera) (ready bool, tracks []string) {
	info, found, err := mediamtx.GetPath(apiBase, mc.UUID)
	if err != nil {
		return false, nil
	}
	ready = found && info.Ready
	mc.mu.Lock()
	defer mc.mu.Unlock()
	if mc.Local == nil {
		return ready, info.Tracks
	}
	if mc.Streaming != ready {
		mc.Streaming = ready
		mc.Freshness = time.Now().UTC()
	}
	if ready {
		if v, a := codecsFromTracks(info.Tracks); v != "" {
			mc.Local.videoCodec, mc.Local.audioCodec = v, a
		}
	}
	return ready, info.Tracks
}

// moveLocalPTZ turns a local camera over ONVIF.
func moveLocalPTZ(ctx context.Context, mc *ManagedCamera, dir, durationMs int) error {
	mc.mu.RLock()
	var client *onvifClient
	if mc.Local != nil {
		client = mc.Local.onvif
	}
	mc.mu.RUnlock()
	if client == nil {
		return fmt.Errorf("pan/tilt is not set up for this camera (no ONVIF port)")
	}
	return client.Move(ctx, dir, time.Duration(durationMs)*time.Millisecond)
}

// ----------------------------------------------------------------------------
// HTTP: GET and POST /api/v1/cameras/local
// ----------------------------------------------------------------------------

type localCameraRequest struct {
	Name      string `json:"name"`
	Host      string `json:"host"`
	RTSPPort  int    `json:"rtsp_port"`
	Path      string `json:"path"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	ONVIFPort int    `json:"onvif_port"`
	// SkipCheck saves the camera even when it does not answer right now.
	SkipCheck bool `json:"skip_check"`
}

// normalizeLocalCameraRequest trims and validates what the user typed, and
// fills in the usual ports and path.
func normalizeLocalCameraRequest(req *localCameraRequest) error {
	req.Name = strings.TrimSpace(req.Name)
	req.Host = strings.TrimSpace(req.Host)
	req.Path = strings.TrimSpace(req.Path)
	req.Username = strings.TrimSpace(req.Username)
	if req.RTSPPort == 0 {
		req.RTSPPort = 554
	}
	if req.Path == "" {
		req.Path = "/stream1"
	}
	if !strings.HasPrefix(req.Path, "/") {
		req.Path = "/" + req.Path
	}
	switch {
	case req.Name == "" || len(req.Name) > 60:
		return fmt.Errorf("give the camera a name (at most 60 characters)")
	case req.Host == "":
		return fmt.Errorf("enter the camera's address on your network, for example 192.168.0.50")
	case strings.Contains(req.Host, "://") || strings.ContainsAny(req.Host, "/@ "):
		return fmt.Errorf("enter only the camera's address (for example 192.168.0.50), without rtsp:// or a path")
	case net.ParseIP(req.Host) == nil && !localHostValid.MatchString(req.Host):
		return fmt.Errorf("that does not look like a network address")
	case req.RTSPPort < 1 || req.RTSPPort > 65535:
		return fmt.Errorf("the video port must be between 1 and 65535")
	case req.ONVIFPort < 0 || req.ONVIFPort > 65535:
		return fmt.Errorf("the pan/tilt port must be between 0 and 65535")
	case len(req.Path) > 200 || strings.ContainsAny(req.Path, " \t\r\n\"'<>"):
		return fmt.Errorf("the stream path has characters a camera path cannot have")
	case len(req.Username) > 64 || len(req.Password) > 128:
		return fmt.Errorf("the user or password is too long")
	case strings.ContainsAny(req.Username+req.Password, "\r\n"):
		return fmt.Errorf("the user or password has a line break in it")
	case req.Username == "" && req.Password != "":
		return fmt.Errorf("enter the camera's user as well as its password")
	}
	return nil
}

// localStreamName picks a friendly stream name no other camera uses.
func localStreamName(p *profile.Profile, name string) string {
	taken := map[string]bool{}
	for id, cam := range p.Cameras {
		taken[id] = true
		if n := cam.StreamConfig.RTSPPath; n != "" {
			taken[n] = true
		}
	}
	for id, cam := range p.LocalCameras {
		taken[id] = true
		if cam.StreamName != "" {
			taken[cam.StreamName] = true
		}
	}
	base := slugStreamName(name)
	if reservedStreamNames[base] || cameraIDLike.MatchString(base) || isLocalCameraID(base) {
		base = "cam_" + base
	}
	out := base
	for i := 2; taken[out]; i++ {
		suffix := fmt.Sprintf("_%d", i)
		trim := base
		if len(trim)+len(suffix) > maxStreamNameLen {
			trim = strings.TrimRight(trim[:maxStreamNameLen-len(suffix)], "_")
		}
		out = trim + suffix
	}
	return out
}

// asSentence shows an error text to the user: capital first, full stop last.
func asSentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:] + "."
}

var errLocalCameraExists = errors.New("that camera stream is already in BombeCam")
var errLocalCameraLimit = fmt.Errorf("BombeCam holds at most %d local cameras", maxLocalCameras)

// probeLocalCamera is replaced in tests.
var probeLocalCamera = probeRTSP

func handleLocalCameras(w http.ResponseWriter, r *http.Request, sm *StreamManager, optPM ...profile.ProfileManager) {
	if om := GatewayOperatorManager(); om != nil {
		if !om.ValidateSecurityBoundary(w, r, signInRequired(r)) {
			return
		}
	}
	pm := getEffectivePM(optPM...)
	if pm == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "profile_unavailable", "message": "BombeCam's settings are not available right now."})
		return
	}
	switch r.Method {
	case http.MethodGet:
		out := []profile.LocalCameraView{}
		if prof := pm.GetProfile(); prof != nil {
			for _, c := range prof.LocalCameras {
				out = append(out, c.View())
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		writeJSON(w, http.StatusOK, map[string]any{"cameras": out, "max": maxLocalCameras})
	case http.MethodPost:
		handleLocalCameraAdd(w, r, sm, pm)
	default:
		http.Error(w, "GET or POST required", http.StatusMethodNotAllowed)
	}
}

func handleLocalCameraAdd(w http.ResponseWriter, r *http.Request, sm *StreamManager, pm profile.ProfileManager) {
	var req localCameraRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request", "message": "The request could not be read."})
		return
	}
	if err := normalizeLocalCameraRequest(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request", "message": asSentence(err.Error())})
		return
	}
	target := rtspTarget{Host: req.Host, Port: req.RTSPPort, Path: req.Path, Username: req.Username, Password: req.Password}

	checked := false
	var probe rtspProbeResult
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	res, err := probeLocalCamera(ctx, target)
	cancel()
	switch {
	case err == nil:
		checked, probe = true, res
	case errors.Is(err, errRTSPUnauthorized):
		// never saved: a wrong password would only keep failing
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "wrong_credentials",
			"message": "The camera refused that user or password. On a Tapo camera this is the Camera Account from the Tapo app (camera settings, Advanced Settings), not your TP-Link login."})
		return
	case errors.Is(err, errRTSPNotFound):
		if !req.SkipCheck {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "no_stream",
				"message": "The camera answered, but it has no video at " + req.Path + ". Tapo cameras use /stream1 (full quality) and /stream2 (smaller)."})
			return
		}
	default:
		if !req.SkipCheck {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unreachable", "can_skip": true,
				"message": "BombeCam could not reach the camera: " + err.Error() + ". Check the address and that the camera is on."})
			return
		}
	}

	id, err := newLocalCameraID()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal", "message": "Could not create the camera."})
		return
	}
	var saved profile.LocalCamera
	_, err = pm.Update(r.Context(), func(p *profile.Profile) error {
		if len(p.LocalCameras) >= maxLocalCameras {
			return errLocalCameraLimit
		}
		for _, c := range p.LocalCameras {
			if strings.EqualFold(c.Host, req.Host) && c.RTSPPort == req.RTSPPort && c.Path == req.Path {
				return errLocalCameraExists
			}
		}
		if p.LocalCameras == nil {
			p.LocalCameras = map[string]profile.LocalCamera{}
		}
		saved = profile.LocalCamera{
			ID: id, Name: req.Name, Host: req.Host, RTSPPort: req.RTSPPort, Path: req.Path,
			Username: req.Username, Password: profile.SecretString(req.Password), ONVIFPort: req.ONVIFPort,
			StreamName: localStreamName(p, req.Name), AddedAt: time.Now().UTC(),
		}
		p.LocalCameras[id] = saved
		return nil
	})
	switch {
	case errors.Is(err, errLocalCameraExists):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "already_added", "message": "That camera stream is already in BombeCam."})
		return
	case errors.Is(err, errLocalCameraLimit):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "too_many", "message": err.Error() + "."})
		return
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "save_failed", "message": "The camera could not be saved."})
		return
	}

	sm.upsertLocalCamera(saved)
	if mc, ok := sm.GetCamera(id); ok && checked {
		mc.mu.Lock()
		if mc.Local != nil {
			mc.Local.videoCodec, mc.Local.audioCodec = strings.ToLower(probe.VideoCodec), strings.ToLower(probe.AudioCodec)
		}
		mc.mu.Unlock()
	}
	syncStreamNames(r.Context(), pm, sm)
	kickIntegrations()
	fmt.Printf("[local] added camera %q (%s) at %s\n", saved.Name, id, target.requestURL())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"camera":      saved.View(),
		"checked":     checked,
		"video_codec": strings.ToLower(probe.VideoCodec),
		"audio_codec": strings.ToLower(probe.AudioCodec),
	})
}
