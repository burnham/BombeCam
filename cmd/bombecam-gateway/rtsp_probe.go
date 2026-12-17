package main

import (
	"bufio"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// A small RTSP client that only asks a camera to describe a stream. BombeCam
// uses it when a local camera is added: it tells a wrong address from a
// wrong password, and reads which video and audio the camera sends.
// MediaMTX does the real streaming.

var (
	errRTSPUnauthorized = errors.New("the camera refused the user or password")
	errRTSPNotFound     = errors.New("the camera has no stream at that path")
)

// rtspProbeResult is what DESCRIBE told us about a stream.
type rtspProbeResult struct {
	VideoCodec string // "H264", "H265", ... ("" when the stream has no video)
	AudioCodec string // "PCMA", "MPEG4-GENERIC", ... ("" when it has no audio)
}

// rtspTarget is where and how to ask.
type rtspTarget struct {
	Host     string
	Port     int
	Path     string
	Username string
	Password string
}

// requestURL is the stream's address without the user and password, as it
// goes on the request line.
func (t rtspTarget) requestURL() string {
	u := url.URL{Scheme: "rtsp", Host: net.JoinHostPort(t.Host, strconv.Itoa(t.Port)), Path: t.Path}
	return u.String()
}

// sourceURL is the address MediaMTX reads from, with the user and password.
// Never log it.
func (t rtspTarget) sourceURL() string {
	u := url.URL{Scheme: "rtsp", Host: net.JoinHostPort(t.Host, strconv.Itoa(t.Port)), Path: t.Path}
	if t.Username != "" {
		u.User = url.UserPassword(t.Username, t.Password)
	}
	return u.String()
}

type rtspResponse struct {
	Status  int
	Headers map[string][]string // lower-case names
	Body    string
}

func readRTSPResponse(br *bufio.Reader) (rtspResponse, error) {
	var resp rtspResponse
	line, err := br.ReadString('\n')
	if err != nil {
		return resp, err
	}
	fields := strings.Fields(line)
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "RTSP/") {
		return resp, fmt.Errorf("not an RTSP answer")
	}
	if resp.Status, err = strconv.Atoi(fields[1]); err != nil {
		return resp, fmt.Errorf("not an RTSP answer")
	}
	resp.Headers = map[string][]string{}
	for {
		line, err = br.ReadString('\n')
		if err != nil {
			return resp, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if i := strings.Index(line, ":"); i > 0 {
			k := strings.ToLower(strings.TrimSpace(line[:i]))
			resp.Headers[k] = append(resp.Headers[k], strings.TrimSpace(line[i+1:]))
		}
	}
	if cl := resp.Headers["content-length"]; len(cl) > 0 {
		n, _ := strconv.Atoi(cl[0])
		if n > 0 && n <= 64<<10 {
			body := make([]byte, n)
			if _, err := io.ReadFull(br, body); err != nil {
				return resp, err
			}
			resp.Body = string(body)
		}
	}
	return resp, nil
}

// parseAuthParams reads key="value" pairs from a WWW-Authenticate challenge.
func parseAuthParams(s string) map[string]string {
	out := map[string]string{}
	for _, part := range splitAuthParams(s) {
		i := strings.Index(part, "=")
		if i <= 0 {
			continue
		}
		out[strings.ToLower(strings.TrimSpace(part[:i]))] = strings.Trim(strings.TrimSpace(part[i+1:]), `"`)
	}
	return out
}

// splitAuthParams splits on commas that are outside quotes.
func splitAuthParams(s string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
			cur.WriteRune(r)
		case r == ',' && !quoted:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// rtspAuthorization answers the camera's challenge: Digest when offered,
// else Basic. It returns "" when no known scheme is offered.
func rtspAuthorization(challenges []string, method, uri, user, pass string) string {
	basic := false
	for _, c := range challenges {
		scheme, rest, _ := strings.Cut(strings.TrimSpace(c), " ")
		switch strings.ToLower(scheme) {
		case "digest":
			p := parseAuthParams(rest)
			if alg := strings.ToLower(p["algorithm"]); alg != "" && alg != "md5" {
				continue
			}
			ha1 := md5hex(user + ":" + p["realm"] + ":" + pass)
			ha2 := md5hex(method + ":" + uri)
			response := md5hex(ha1 + ":" + p["nonce"] + ":" + ha2)
			h := fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s"`,
				user, p["realm"], p["nonce"], uri, response)
			if op, ok := p["opaque"]; ok {
				h += fmt.Sprintf(`, opaque="%s"`, op)
			}
			return h
		case "basic":
			basic = true
		}
	}
	if basic {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	}
	return ""
}

// parseSDPCodecs reads the first video and audio codec names from an SDP.
func parseSDPCodecs(sdp string) rtspProbeResult {
	var res rtspProbeResult
	media := ""
	static := map[string]string{"0": "PCMU", "8": "PCMA", "26": "JPEG", "14": "MPA"}
	payload := ""
	set := func(name string) {
		name = strings.ToUpper(name)
		switch media {
		case "video":
			if res.VideoCodec == "" {
				res.VideoCodec = name
			}
		case "audio":
			if res.AudioCodec == "" {
				res.AudioCodec = name
			}
		}
	}
	for _, raw := range strings.Split(sdp, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "m="):
			f := strings.Fields(line[2:])
			media, payload = "", ""
			if len(f) >= 4 {
				media, payload = f[0], f[3]
				if name, ok := static[payload]; ok {
					set(name)
				}
			}
		case strings.HasPrefix(line, "a=rtpmap:"):
			f := strings.Fields(line[len("a=rtpmap:"):])
			if len(f) == 2 && f[0] == payload {
				name, _, _ := strings.Cut(f[1], "/")
				// a dynamic payload names its codec here; it wins over the table
				switch media {
				case "video":
					res.VideoCodec = strings.ToUpper(name)
				case "audio":
					res.AudioCodec = strings.ToUpper(name)
				}
			}
		}
	}
	return res
}

// probeRTSP asks the camera to describe the stream. It returns
// errRTSPUnauthorized or errRTSPNotFound for those answers, and a plain
// error when the camera cannot be reached or does not speak RTSP.
func probeRTSP(ctx context.Context, t rtspTarget) (rtspProbeResult, error) {
	var res rtspProbeResult
	d := net.Dialer{Timeout: 4 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(t.Host, strconv.Itoa(t.Port)))
	if err != nil {
		return res, fmt.Errorf("no answer from %s on port %d", t.Host, t.Port)
	}
	defer conn.Close()
	deadline := time.Now().Add(6 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	br := bufio.NewReader(conn)
	uri := t.requestURL()

	send := func(cseq int, auth string) (rtspResponse, error) {
		var b strings.Builder
		fmt.Fprintf(&b, "DESCRIBE %s RTSP/1.0\r\nCSeq: %d\r\nAccept: application/sdp\r\nUser-Agent: BombeCam\r\n", uri, cseq)
		if auth != "" {
			fmt.Fprintf(&b, "Authorization: %s\r\n", auth)
		}
		b.WriteString("\r\n")
		if _, err := io.WriteString(conn, b.String()); err != nil {
			return rtspResponse{}, err
		}
		return readRTSPResponse(br)
	}

	resp, err := send(1, "")
	if err != nil {
		return res, fmt.Errorf("%s answered on port %d, but not as a camera stream (RTSP)", t.Host, t.Port)
	}
	if resp.Status == 401 {
		if t.Username == "" {
			return res, errRTSPUnauthorized
		}
		auth := rtspAuthorization(resp.Headers["www-authenticate"], "DESCRIBE", uri, t.Username, t.Password)
		if auth == "" {
			return res, errRTSPUnauthorized
		}
		if resp, err = send(2, auth); err != nil {
			return res, fmt.Errorf("the camera closed the connection while signing in")
		}
	}
	switch {
	case resp.Status == 401 || resp.Status == 403:
		return res, errRTSPUnauthorized
	case resp.Status == 404:
		return res, errRTSPNotFound
	case resp.Status/100 != 2:
		return res, fmt.Errorf("the camera answered with RTSP status %d", resp.Status)
	}
	return parseSDPCodecs(resp.Body), nil
}
