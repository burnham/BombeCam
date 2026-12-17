package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Pan/tilt for local cameras over ONVIF (Profile S): ContinuousMove, then
// Stop when the pulse is over. Only what BombeCam's arrows need.

var errONVIFUnauthorized = errors.New("the camera refused the user or password (ONVIF)")

const (
	onvifPasswordDigest = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest"
	onvifBase64Binary   = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-soap-message-security-1.0#Base64Binary"
	onvifPTZSpeed       = 0.5
)

// onvifClient talks to one camera. The addresses and the profile are found
// on first use and kept.
type onvifClient struct {
	host string
	port int
	user string
	pass string
	http *http.Client

	mu           sync.Mutex
	ready        bool
	clockOffset  time.Duration // camera clock minus ours
	mediaURL     string
	ptzURL       string
	profileToken string
	moveGen      uint64 // bumped by every move or stop; an older pulse's stop is skipped
}

func newONVIFClient(host string, port int, user, pass string) *onvifClient {
	return &onvifClient{host: host, port: port, user: user, pass: pass, http: &http.Client{Timeout: 5 * time.Second}}
}

func (c *onvifClient) deviceURL() string {
	return "http://" + net.JoinHostPort(c.host, strconv.Itoa(c.port)) + "/onvif/device_service"
}

// localURL keeps the path of an address the camera reported but always goes
// to the host and port BombeCam was given.
func (c *onvifClient) localURL(reported string) string {
	path := "/onvif/service"
	if u, err := url.Parse(strings.TrimSpace(reported)); err == nil && u.Path != "" {
		path = u.Path
	}
	return "http://" + net.JoinHostPort(c.host, strconv.Itoa(c.port)) + path
}

func xmlText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// onvifSecurityHeader builds the WS-Security UsernameToken with a password
// digest: Base64(SHA1(nonce + created + password)).
func onvifSecurityHeader(user, pass string, nonce []byte, created time.Time) string {
	ts := created.UTC().Format("2006-01-02T15:04:05.000Z")
	h := sha1.New()
	h.Write(nonce)
	h.Write([]byte(ts))
	h.Write([]byte(pass))
	digest := base64.StdEncoding.EncodeToString(h.Sum(nil))
	return `<wsse:Security s:mustUnderstand="1" xmlns:wsse="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd" xmlns:wsu="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd">` +
		`<wsse:UsernameToken><wsse:Username>` + xmlText(user) + `</wsse:Username>` +
		`<wsse:Password Type="` + onvifPasswordDigest + `">` + digest + `</wsse:Password>` +
		`<wsse:Nonce EncodingType="` + onvifBase64Binary + `">` + base64.StdEncoding.EncodeToString(nonce) + `</wsse:Nonce>` +
		`<wsu:Created>` + ts + `</wsu:Created></wsse:UsernameToken></wsse:Security>`
}

func onvifEnvelope(header, body string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">` +
		`<s:Header>` + header + `</s:Header><s:Body>` + body + `</s:Body></s:Envelope>`
}

// call posts one SOAP request and returns the answer's body.
func (c *onvifClient) call(ctx context.Context, endpoint, body string, signed bool) ([]byte, error) {
	header := ""
	if signed && c.user != "" {
		nonce := make([]byte, 16)
		if _, err := rand.Read(nonce); err != nil {
			return nil, err
		}
		header = onvifSecurityHeader(c.user, c.pass, nonce, time.Now().Add(c.clockOffset))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(onvifEnvelope(header, body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/soap+xml; charset=utf-8")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("no answer from the camera's ONVIF port %d", c.port)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, errONVIFUnauthorized
	}
	if resp.StatusCode/100 != 2 {
		reason := onvifFaultReason(data)
		if strings.Contains(strings.ToLower(reason+string(data)), "notauthorized") || strings.Contains(strings.ToLower(reason), "not authorized") {
			return nil, errONVIFUnauthorized
		}
		if reason == "" {
			reason = fmt.Sprintf("status %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("the camera refused the ONVIF request: %s", reason)
	}
	return data, nil
}

// onvifFaultReason reads the text of a SOAP fault.
func onvifFaultReason(data []byte) string {
	var env struct {
		Body struct {
			Fault struct {
				Reason struct {
					Text string `xml:"Text"`
				} `xml:"Reason"`
			} `xml:"Fault"`
		} `xml:"Body"`
	}
	if xml.Unmarshal(data, &env) != nil {
		return ""
	}
	return strings.TrimSpace(env.Body.Fault.Reason.Text)
}

type onvifDateTimeEnvelope struct {
	Body struct {
		Resp struct {
			DT struct {
				UTC struct {
					Time struct {
						Hour   int `xml:"Hour"`
						Minute int `xml:"Minute"`
						Second int `xml:"Second"`
					} `xml:"Time"`
					Date struct {
						Year  int `xml:"Year"`
						Month int `xml:"Month"`
						Day   int `xml:"Day"`
					} `xml:"Date"`
				} `xml:"UTCDateTime"`
			} `xml:"SystemDateAndTime"`
		} `xml:"GetSystemDateAndTimeResponse"`
	} `xml:"Body"`
}

// parseONVIFTime reads the camera's UTC clock from GetSystemDateAndTime.
func parseONVIFTime(data []byte) (time.Time, bool) {
	var env onvifDateTimeEnvelope
	if xml.Unmarshal(data, &env) != nil {
		return time.Time{}, false
	}
	u := env.Body.Resp.DT.UTC
	if u.Date.Year == 0 {
		return time.Time{}, false
	}
	return time.Date(u.Date.Year, time.Month(u.Date.Month), u.Date.Day, u.Time.Hour, u.Time.Minute, u.Time.Second, 0, time.UTC), true
}

type onvifCapabilitiesEnvelope struct {
	Body struct {
		Resp struct {
			Caps struct {
				Media struct {
					XAddr string `xml:"XAddr"`
				} `xml:"Media"`
				PTZ struct {
					XAddr string `xml:"XAddr"`
				} `xml:"PTZ"`
			} `xml:"Capabilities"`
		} `xml:"GetCapabilitiesResponse"`
	} `xml:"Body"`
}

type onvifProfilesEnvelope struct {
	Body struct {
		Resp struct {
			Profiles []struct {
				Token string `xml:"token,attr"`
				PTZ   *struct {
					Token string `xml:"token,attr"`
				} `xml:"PTZConfiguration"`
			} `xml:"Profiles"`
		} `xml:"GetProfilesResponse"`
	} `xml:"Body"`
}

// parseONVIFProfileToken picks the first profile that has pan/tilt, else the
// first profile.
func parseONVIFProfileToken(data []byte) string {
	var env onvifProfilesEnvelope
	if xml.Unmarshal(data, &env) != nil {
		return ""
	}
	first := ""
	for _, p := range env.Body.Resp.Profiles {
		if p.Token == "" {
			continue
		}
		if p.PTZ != nil {
			return p.Token
		}
		if first == "" {
			first = p.Token
		}
	}
	return first
}

// prepare finds the camera's clock, service addresses and profile once.
func (c *onvifClient) prepare(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ready {
		return nil
	}
	// The digest carries a timestamp, so follow the camera's clock.
	if data, err := c.call(ctx, c.deviceURL(), `<tds:GetSystemDateAndTime xmlns:tds="http://www.onvif.org/ver10/device/wsdl"/>`, false); err == nil {
		if camTime, ok := parseONVIFTime(data); ok {
			c.clockOffset = time.Until(camTime)
		}
	}
	data, err := c.call(ctx, c.deviceURL(), `<tds:GetCapabilities xmlns:tds="http://www.onvif.org/ver10/device/wsdl"><tds:Category>All</tds:Category></tds:GetCapabilities>`, true)
	if err != nil {
		return err
	}
	var caps onvifCapabilitiesEnvelope
	_ = xml.Unmarshal(data, &caps)
	if strings.TrimSpace(caps.Body.Resp.Caps.PTZ.XAddr) == "" {
		return fmt.Errorf("this camera does not offer pan/tilt over ONVIF")
	}
	c.mediaURL = c.localURL(caps.Body.Resp.Caps.Media.XAddr)
	c.ptzURL = c.localURL(caps.Body.Resp.Caps.PTZ.XAddr)

	data, err = c.call(ctx, c.mediaURL, `<trt:GetProfiles xmlns:trt="http://www.onvif.org/ver10/media/wsdl"/>`, true)
	if err != nil {
		return err
	}
	c.profileToken = parseONVIFProfileToken(data)
	if c.profileToken == "" {
		return fmt.Errorf("the camera reported no ONVIF profile")
	}
	c.ready = true
	return nil
}

// onvifVelocity maps BombeCam's directions to a pan/tilt speed:
// 1 left, 2 right, 3 up, 4 down.
func onvifVelocity(dir int) (x, y float64, ok bool) {
	switch dir {
	case 1:
		return -onvifPTZSpeed, 0, true
	case 2:
		return onvifPTZSpeed, 0, true
	case 3:
		return 0, onvifPTZSpeed, true
	case 4:
		return 0, -onvifPTZSpeed, true
	}
	return 0, 0, false
}

func onvifContinuousMoveBody(token string, x, y float64) string {
	return `<tptz:ContinuousMove xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl"><tptz:ProfileToken>` + xmlText(token) +
		`</tptz:ProfileToken><tptz:Velocity><tt:PanTilt xmlns:tt="http://www.onvif.org/ver10/schema" x="` +
		strconv.FormatFloat(x, 'f', 2, 64) + `" y="` + strconv.FormatFloat(y, 'f', 2, 64) + `"/></tptz:Velocity></tptz:ContinuousMove>`
}

func onvifStopBody(token string) string {
	return `<tptz:Stop xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl"><tptz:ProfileToken>` + xmlText(token) +
		`</tptz:ProfileToken><tptz:PanTilt>true</tptz:PanTilt><tptz:Zoom>false</tptz:Zoom></tptz:Stop>`
}

func (c *onvifClient) stop(ctx context.Context) error {
	c.mu.Lock()
	endpoint, token := c.ptzURL, c.profileToken
	c.mu.Unlock()
	_, err := c.call(ctx, endpoint, onvifStopBody(token), true)
	return err
}

// Move turns the camera in dir for duration, then stops it. dir 0 stops at
// once. A newer move or stop replaces the stop of an older pulse, so holding
// an arrow (overlapping pulses) keeps the camera turning.
func (c *onvifClient) Move(ctx context.Context, dir int, duration time.Duration) error {
	if err := c.prepare(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	c.moveGen++
	gen := c.moveGen
	endpoint, token := c.ptzURL, c.profileToken
	c.mu.Unlock()

	x, y, ok := onvifVelocity(dir)
	if !ok {
		return c.stop(ctx)
	}
	if _, err := c.call(ctx, endpoint, onvifContinuousMoveBody(token, x, y), true); err != nil {
		return err
	}
	if duration <= 0 {
		duration = 400 * time.Millisecond
	}
	time.AfterFunc(duration, func() {
		c.mu.Lock()
		current := c.moveGen == gen
		c.mu.Unlock()
		if !current {
			return
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.stop(stopCtx)
	})
	return nil
}
