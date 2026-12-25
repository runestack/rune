package startup

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	acmesvc "github.com/runestack/rune/pkg/networking/acme"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var acmeMode = &types.ExposeServiceTLS{Mode: types.ExposeTLSModeACME}

func webRequest(host string) acmesvc.Request {
	return acmesvc.Request{Namespace: "prod", Name: "web", Host: host}
}

// gatedIssuer fails until open is set. An issuance waits for gate, when set.
type gatedIssuer struct {
	countingIssuer
	open atomic.Bool
	gate chan struct{}
}

func (i *gatedIssuer) Issue(ctx context.Context, host string) ([]byte, []byte, error) {
	cert, key, _ := i.countingIssuer.Issue(ctx, host)
	if i.gate != nil {
		<-i.gate
	}
	if !i.open.Load() {
		return nil, nil, errors.New("acme unavailable")
	}
	return cert, key, nil
}

// A host moved from ACME to manual TLS keeps its manual cert, even one ACME
// would consider due, whatever the old request was doing.
func TestACMEForget_AHostMovedToManualTLSKeepsItsCert(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	manual, manualKey := selfSignedFor(t, manualHost, 2, 7*24*time.Hour)
	for _, inProgress := range []bool{false, true} {
		name := "retrying"
		if inProgress {
			name = "issuance in progress"
		}
		t.Run(name, func(t *testing.T) {
			iss := &gatedIssuer{countingIssuer: countingIssuer{cert: issued, key: issuedKey}}
			if inProgress {
				iss.gate = make(chan struct{})
			}
			h := openManualTLS(t, exposed("web", "/", acmeMode))
			h.put("web-tls", manual, manualKey)
			h.start(iss)
			require.Eventually(t, func() bool { return iss.calls.Load() > 0 }, 10*time.Second, time.Millisecond)

			h.change("web", func(s *types.Service) { s.Expose.TLS = manualMode("web-tls") })
			h.served(manual, "after the move")
			iss.open.Store(true)
			if inProgress {
				close(iss.gate)
				require.Eventually(t, func() bool { return len(h.logs.matching("its result is not stored")) == 1 },
					10*time.Second, time.Millisecond)
			}
			calls := iss.calls.Load()
			time.Sleep(100 * time.Millisecond) // several retry intervals
			assert.Equal(t, calls, iss.calls.Load(), "still issuing")
			h.served(manual, "once ACME recovered")
			_, tracked := h.orch.Status(webRequest(manualHost))
			assert.False(t, tracked)
		})
	}
}

// A service that stops asking for ACME has its request dropped.
func TestACMEForget_AServiceThatStopsAskingIsForgotten(t *testing.T) {
	for name, edit := range map[string]func(*types.Service){
		"drops expose":          func(s *types.Service) { s.Expose = nil },
		"drops TLS":             func(s *types.Service) { s.Expose.TLS = nil },
		"moves to a bad secret": func(s *types.Service) { s.Expose.TLS = manualMode("missing") },
		"changes host":          func(s *types.Service) { s.Expose.Host = "new.example.com" },
		"is deleted":            nil,
	} {
		t.Run(name, func(t *testing.T) {
			h := newManualTLS(t, &gatedIssuer{}, exposed("web", "/", acmeMode))
			h.wait(1)
			_, tracked := h.orch.Status(webRequest(manualHost))
			require.True(t, tracked)
			if edit != nil {
				h.change("web", edit)
			} else {
				require.NoError(t, h.st.Delete(context.Background(), types.ResourceTypeService, "prod", "web"))
				h.wait(1)
			}
			_, tracked = h.orch.Status(webRequest(manualHost))
			assert.False(t, tracked)
			_, tracked = h.orch.Status(webRequest("new.example.com"))
			assert.Equal(t, name == "changes host", tracked)
		})
	}
}

// A request still wanted is left alone, its backoff included.
func TestACMEForget_AWantedRequestIsKept(t *testing.T) {
	iss := &gatedIssuer{} // fails
	h := openManualTLS(t, exposed("web", "/", acmeMode))
	h.retry = time.Hour
	h.start(iss)
	h.wait(20)
	assert.Empty(t, h.logs.matching("ACME request dropped"))
	assert.EqualValues(t, 1, iss.calls.Load(), "retried before its backoff")
}

// A manual service's cert wins over an ACME service on the same host, listed
// first or last and even when ACME would consider it due. Once the secret
// cannot provide one, ACME takes the host over, and gives it back after.
func TestACMEForget_AManualCertWinsASharedHost(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	manual, manualKey := selfSignedFor(t, manualHost, 2, 7*24*time.Hour)
	_, otherKey := selfSigned(t, manualHost, 3)
	for _, manualName := range []string{"api", "zed"} { // services are listed by name
		for _, lose := range []string{"deleted", "mismatched", "empty"} {
			t.Run(manualName+" "+lose, func(t *testing.T) {
				iss := &countingIssuer{cert: issued, key: issuedKey}
				h := openManualTLS(t, exposed("web", "/", acmeMode), exposed(manualName, "/api", manualMode("tls")))
				h.put("tls", manual, manualKey)
				h.start(iss)
				h.wait(20)
				assert.Zero(t, iss.calls.Load(), "issued over a manual cert")
				h.served(manual, "shared host")

				switch lose {
				case "deleted":
					h.drop("tls")
				case "mismatched":
					h.put("tls", manual, otherKey)
				case "empty":
					h.put("tls", nil, nil)
				}
				require.Eventually(t, func() bool { return len(h.logs.matching("acme cert issued")) == 1 },
					10*time.Second, time.Millisecond)
				h.served(issued, "without a manual cert")

				h.put("tls", manual, manualKey)
				h.wait(2)
				h.served(manual, "once the secret is back")
				_, tracked := h.orch.Status(webRequest(manualHost))
				assert.False(t, tracked)
			})
		}
	}
}

// While a manual cert cannot be written, ACME does not take the host.
func TestACMEForget_AFailingManualWriteKeepsTheHost(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	manual, manualKey := selfSigned(t, manualHost, 2)
	iss := &countingIssuer{cert: issued, key: issuedKey}
	h := openManualTLS(t, exposed("api", "/api", manualMode("tls")), exposed("web", "/", acmeMode))
	h.put("tls", manual, manualKey)
	h.certs.failing.Store(true)
	h.start(iss)
	h.wait(10)
	assert.Zero(t, iss.calls.Load())
	h.certs.failing.Store(false)
	h.wait(2)
	h.served(manual, "once the store recovered")
}

// The host's ACME request is dropped before its manual cert is written, or
// an issuance could land on top. Requests for other hosts stay.
func TestACMEForget_TheRequestIsDroppedBeforeTheManualWrite(t *testing.T) {
	manual, manualKey := selfSigned(t, manualHost, 1)
	other := exposed("other", "/", acmeMode)
	other.Expose.Host = "other.example.com"
	h := openManualTLS(t, exposed("web", "/", acmeMode), other)
	h.put("web-tls", manual, manualKey)
	var early atomic.Bool
	h.certs.onSet = func(host string) {
		if _, tracked := h.orch.Status(webRequest(host)); tracked {
			early.Store(true)
		}
	}
	h.start(&gatedIssuer{})
	h.wait(1)
	h.change("web", func(s *types.Service) { s.Expose.TLS = manualMode("web-tls") })
	h.served(manual, "after the move")
	assert.False(t, early.Load(), "written while the ACME request was live")
	assert.Len(t, h.logs.matching("ACME request dropped"), 1)
}

// A secret that cannot be read for now does not give its host to ACME.
func TestACMEForget_AnUnreadableSecretKeepsTheHost(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	manual, manualKey := selfSignedFor(t, manualHost, 2, 7*24*time.Hour)
	iss := &countingIssuer{cert: issued, key: issuedKey}
	h := openManualTLS(t, exposed("api", "/api", manualMode("tls")), exposed("web", "/", acmeMode))
	h.put("tls", manual, manualKey)
	h.start(iss)
	h.wait(1)
	h.st.failSecret.Store("*")
	h.wait(10)
	_, tracked := h.orch.Status(webRequest(manualHost))
	assert.False(t, tracked)
	assert.Zero(t, iss.calls.Load())
	h.served(manual, "while unreadable")
}

// Nor does one that cannot be read when runed starts. ACME stays out until
// the secret is read, and takes over if it turns out to be missing.
func TestACMEForget_ASecretUnreadableAtStartKeepsTheHost(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	manual, manualKey := selfSignedFor(t, manualHost, 2, 7*24*time.Hour)
	iss := &countingIssuer{cert: issued, key: issuedKey}
	h := openManualTLS(t, exposed("api", "/api", manualMode("tls")), exposed("web", "/", acmeMode))
	h.put("tls", manual, manualKey)
	stop := h.start(iss)
	h.wait(2)
	stop()
	h.st.failSecret.Store("*")
	h.start(iss)
	h.wait(10)
	_, tracked := h.orch.Status(webRequest(manualHost))
	assert.False(t, tracked)
	h.st.failSecret.Store("")
	h.wait(2)
	assert.Zero(t, iss.calls.Load())
	h.served(manual, "once readable")

	h.drop("tls")
	require.Eventually(t, func() bool { return len(h.logs.matching("acme cert issued")) == 1 }, 10*time.Second, time.Millisecond)
}

// A secret that cannot be read does not stop the ACME service in charge.
func TestACMEForget_AnUnreadableSecretLeavesACMEInCharge(t *testing.T) {
	h := newManualTLS(t, &gatedIssuer{}, exposed("web", "/", acmeMode))
	h.wait(1)
	h.st.failSecret.Store("*")
	h.add(exposed("api", "/api", manualMode("tls")))
	h.wait(5)
	_, tracked := h.orch.Status(webRequest(manualHost))
	assert.True(t, tracked)
	assert.Empty(t, h.logs.matching("ACME request dropped"))
	assert.Len(t, h.logs.matching("the host's cert is left as it is"), 1)
	assert.Empty(t, h.logs.matching("ACME is not started"))
}

// A manual secret that keeps going bad and coming back costs one issuance,
// not one each time, even when its cert is one ACME would renew.
func TestACMEForget_AFlappingSecretIssuesOnce(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	_, otherKey := selfSigned(t, manualHost, 3)
	for name, tc := range map[string]struct {
		validity time.Duration
		calls    int32
	}{"due": {7 * 24 * time.Hour, 1}, "not due": {90 * 24 * time.Hour, 0}} {
		t.Run(name, func(t *testing.T) {
			manual, manualKey := selfSignedFor(t, manualHost, 2, tc.validity)
			iss := &countingIssuer{cert: issued, key: issuedKey}
			h := openManualTLS(t, exposed("api", "/api", manualMode("tls")), exposed("web", "/", acmeMode))
			h.put("tls", manual, manualKey)
			h.start(iss)
			h.wait(2)
			for i := 0; i < 5; i++ {
				h.put("tls", manual, otherKey)
				require.Eventually(t, func() bool {
					st, ok := h.orch.Status(webRequest(manualHost))
					return ok && st.State == types.IngressCertIssued
				}, 10*time.Second, time.Millisecond)
				if tc.calls > 0 {
					h.served(issued, "while the secret is bad")
				} else {
					h.served(manual, "while the secret is bad")
				}
				h.put("tls", manual, manualKey)
				h.wait(2)
				h.served(manual, "while the secret is good")
			}
			assert.Equal(t, tc.calls, iss.calls.Load())
		})
	}
}

// With no ACME service to turn to, a manual cert that clients reject is
// still served, with a warning.
func TestManualTLS_AUselessCertIsServedWithAWarning(t *testing.T) {
	expired, expiredKey := selfSignedFor(t, manualHost, 1, -time.Minute)
	wrong, wrongKey := selfSigned(t, "other.example.com", 2)
	for name, pair := range map[string][2][]byte{"expired": {expired, expiredKey}, "wrong name": {wrong, wrongKey}} {
		t.Run(name, func(t *testing.T) {
			h := newManualTLS(t, nil, exposed("api", "/", manualMode("tls")))
			h.put("tls", pair[0], pair[1])
			h.wait(10)
			h.served(pair[0], "alone on the host")
			assert.Len(t, h.logs.matching("clients will reject the secret's cert"), 1)
			assert.EqualValues(t, 1, h.certs.writes.Load())
		})
	}
}

// Nor does the warning claim another source when storing the cert fails.
func TestManualTLS_AUselessCertThatCannotBeStoredHasNoOtherSource(t *testing.T) {
	expired, expiredKey := selfSignedFor(t, manualHost, 1, -time.Minute)
	h := openManualTLS(t, exposed("api", "/", manualMode("tls")))
	h.put("tls", expired, expiredKey)
	h.certs.failing.Store(true)
	h.start(nil)
	h.wait(5)
	assert.Empty(t, h.logs.matching("has another source"))
	assert.Len(t, h.logs.matching("clients will reject the secret's cert"), 1)
}

// A cert in use that expires is still the one served while a younger
// service's secret cannot be read.
func TestManualTLS_AnExpiredCertInUseIsNotCalledUnused(t *testing.T) {
	brief, briefKey := selfSignedFor(t, manualHost, 1, 5*time.Second)
	h := openManualTLS(t, exposed("a", "/a", manualMode("a-tls")), exposed("b", "/b", manualMode("b-tls")))
	h.put("a-tls", brief, briefKey)
	h.st.failSecret.Store("b-tls")
	h.start(nil)
	require.Eventually(t, func() bool { return len(h.logs.matching("clients w")) > 0 }, 20*time.Second, 5*time.Millisecond)
	h.served(brief, "after it expired")
	assert.Len(t, h.logs.matching("clients will reject the secret's cert"), 1)
	assert.Empty(t, h.logs.matching("not used, as the host has another source"))
}

// On a host it shares with an ACME service, a manual cert that has expired or
// is for another name is not stored, not even after a restart: each time it
// was, ACME would issue again. It is stored once ACME no longer wants the
// host.
func TestACMEForget_AUselessManualCertYieldsToACME(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	expired, expiredKey := selfSignedFor(t, manualHost, 2, -time.Minute)
	wrong, wrongKey := selfSigned(t, "other.example.com", 3)
	for name, pair := range map[string][2][]byte{"expired": {expired, expiredKey}, "wrong name": {wrong, wrongKey}} {
		t.Run(name, func(t *testing.T) {
			iss := &countingIssuer{cert: issued, key: issuedKey}
			h := openManualTLS(t, exposed("api", "/api", manualMode("tls")), exposed("web", "/", acmeMode))
			h.put("tls", pair[0], pair[1])
			for i := 0; i < 3; i++ {
				stop := h.start(iss)
				require.Eventually(t, func() bool {
					st, ok := h.orch.Status(webRequest(manualHost))
					return ok && st.State == types.IngressCertIssued
				}, 10*time.Second, time.Millisecond)
				h.wait(5)
				h.served(issued, "with a useless manual cert")
				assert.Len(t, h.logs.matching("not used, as the host has another source"), i+1)
				if i < 2 {
					stop()
				}
			}
			assert.EqualValues(t, 1, iss.calls.Load(), "issued again after a restart")

			h.change("web", func(s *types.Service) { s.Expose = nil })
			h.served(pair[0], "once only the manual service is left")
		})
	}
}

// A manual cert holds its host only until it expires. ACME then serves it
// for as long as a service asks for that.
func TestACMEForget_AManualCertThatExpiresGivesTheHostToACME(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	iss := &countingIssuer{cert: issued, key: issuedKey}
	h := openManualTLS(t, exposed("api", "/api", manualMode("tls")), exposed("web", "/", acmeMode))
	brief, briefKey := selfSignedFor(t, manualHost, 2, 5*time.Second)
	h.put("tls", brief, briefKey)
	h.start(iss)
	require.Eventually(t, func() bool { return h.certs.writes.Load() == 1 }, 10*time.Second, time.Millisecond)
	assert.Zero(t, iss.calls.Load(), "issued while the manual cert was good")
	require.Eventually(t, func() bool { return len(h.logs.matching("acme cert issued")) == 1 }, 20*time.Second, 5*time.Millisecond)
	h.wait(5)
	h.served(issued, "after the manual cert expired")
	assert.EqualValues(t, 1, iss.calls.Load())

	h.change("web", func(s *types.Service) { s.Expose = nil })
	h.served(brief, "once only the manual service is left")
}

// ACME does not keep a cert for another host that a manual service stored
// before the ACME one came.
func TestACMEForget_ACMEReplacesAStoredCertForAnotherHost(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	wrong, wrongKey := selfSigned(t, "other.example.com", 2)
	iss := &countingIssuer{cert: issued, key: issuedKey}
	h := openManualTLS(t, exposed("api", "/api", manualMode("tls")))
	h.put("tls", wrong, wrongKey)
	h.start(iss)
	h.wait(2)
	h.served(wrong, "alone on the host")
	h.add(exposed("web", "/", acmeMode))
	require.Eventually(t, func() bool { return len(h.logs.matching("acme cert issued")) == 1 }, 10*time.Second, time.Millisecond)
	h.wait(2)
	h.served(issued, "with an ACME service")
	assert.EqualValues(t, 1, iss.calls.Load())
}

// Any usable manual cert keeps ACME out: when the one in use goes away, the
// host moves to the next.
func TestACMEForget_TheNextManualCertTakesOver(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	first, firstKey := selfSigned(t, manualHost, 2)
	last, lastKey := selfSignedFor(t, manualHost, 3, 7*24*time.Hour)
	iss := &countingIssuer{cert: issued, key: issuedKey}
	h := openManualTLS(t, exposed("a", "/a", manualMode("a-tls")), exposed("b", "/b", manualMode("b-tls")),
		exposed("web", "/", acmeMode))
	h.put("a-tls", first, firstKey)
	h.put("b-tls", last, lastKey)
	h.start(iss)
	h.wait(2)
	h.served(first, "the first service's")
	h.drop("a-tls")
	h.wait(2)
	h.served(last, "once that secret is gone")
	h.put("a-tls", first, firstKey)
	h.wait(2)
	h.served(first, "once it is back")
	assert.Zero(t, iss.calls.Load())

	h.drop("a-tls")
	h.wait(2) // b's cert, which ACME considers due, is stored again
	h.drop("b-tls")
	require.Eventually(t, func() bool { return len(h.logs.matching("acme cert issued")) == 1 }, 10*time.Second, time.Millisecond)
	h.change("web", func(s *types.Service) { s.Expose = nil })
	h.put("b-tls", last, lastKey)
	h.wait(2)
	h.served(last, "once ACME no longer wants the host")
}

// Services sharing a host with different secrets are served the oldest
// one's cert, whichever was rotated last, before and after a restart.
func TestManualTLS_TheOldestServicesCertIsServed(t *testing.T) {
	now := time.Now()
	older, olderKey := selfSigned(t, manualHost, 1)
	younger, youngerKey := selfSigned(t, manualHost, 2)
	_, otherKey := selfSigned(t, manualHost, 3)
	a, b := exposed("a", "/a", manualMode("a-tls")), exposed("b", "/b", manualMode("b-tls"))
	a.Metadata = &types.ServiceMetadata{CreatedAt: now}
	b.Metadata = &types.ServiceMetadata{CreatedAt: now.Add(-time.Hour)}
	h := openManualTLS(t, a, b)
	h.put("b-tls", older, olderKey)
	h.put("a-tls", younger, youngerKey)
	stop := h.start(nil)
	both := func(cert []byte, msg string) {
		t.Helper()
		h.wait(2)
		h.served(cert, msg)
		stop()
		stop = h.start(nil)
		h.wait(2)
		h.served(cert, msg+", after a restart")
	}
	both(older, "both good")
	h.put("a-tls", younger, youngerKey)
	both(older, "the younger one's rotated")
	h.put("b-tls", older, otherKey)
	both(younger, "the older one's bad")
	h.put("b-tls", older, olderKey)
	both(older, "the older one's good again")
}

// A secret that cannot be read yet leaves its host's cert as it is, unless
// an older service already decides it.
func TestManualTLS_AnUnreadableSecretLeavesTheCertAsItIs(t *testing.T) {
	first, firstKey := selfSigned(t, manualHost, 1)
	second, secondKey := selfSigned(t, manualHost, 2)
	third, thirdKey := selfSigned(t, manualHost, 3)
	h := openManualTLS(t, exposed("a", "/a", manualMode("a-tls")), exposed("b", "/b", manualMode("b-tls")))
	h.put("a-tls", first, firstKey)
	h.put("b-tls", second, secondKey)
	stop := h.start(nil)
	h.wait(2)
	h.served(first, "both readable")
	stop()

	h.st.failSecret.Store("a-tls")
	h.start(nil)
	h.wait(5)
	h.st.failSecret.Store("")
	h.served(first, "the first one's unreadable since the restart")
	assert.NotEmpty(t, h.logs.matching("the host's cert is left as it is"))
	assert.Empty(t, h.logs.matching("ACME is not started"), "no service asks for ACME")
	h.wait(2)

	h.drop("a-tls")
	h.wait(2)
	h.served(second, "the first one's gone")
	h.repoint("a", "unread-tls")
	h.put("unread-tls", first, firstKey)
	h.wait(2)
	h.served(first, "repointed")
	h.st.failSecret.Store("b-tls")
	h.put("unread-tls", third, thirdKey)
	h.wait(2)
	h.st.failSecret.Store("")
	h.served(third, "rotated while the younger one's is unreadable")
}

// Replacing the ACME service while a manual secret has never been read does
// not stop ACME.
func TestACMEForget_AReplacedServiceKeepsACMEInCharge(t *testing.T) {
	h := newManualTLS(t, &gatedIssuer{}, exposed("web", "/", acmeMode))
	h.wait(1)
	h.st.failSecret.Store("tls")
	h.add(exposed("api", "/api", manualMode("tls")))
	h.wait(2)
	require.NoError(t, h.st.Delete(context.Background(), types.ResourceTypeService, "prod", "web"))
	h.add(exposed("web2", "/", acmeMode))
	h.wait(2)
	_, tracked := h.orch.Status(acmesvc.Request{Namespace: "prod", Name: "web2", Host: manualHost})
	assert.True(t, tracked)
}

// A secret last read as bad does not hold the host once it is unreadable.
func TestACMEForget_ABadSecretThenUnreadableLetsACMEIn(t *testing.T) {
	manual, _ := selfSigned(t, manualHost, 1)
	_, otherKey := selfSigned(t, manualHost, 2)
	h := openManualTLS(t, exposed("api", "/api", manualMode("tls")))
	h.put("tls", manual, otherKey)
	h.start(&gatedIssuer{})
	h.wait(2)
	h.st.failSecret.Store("*")
	h.add(exposed("web", "/", acmeMode))
	h.wait(2)
	_, tracked := h.orch.Status(webRequest(manualHost))
	assert.True(t, tracked)
}

// slowIssuer takes a while, so that a host left without a cert meanwhile
// would show.
type slowIssuer struct{ countingIssuer }

func (i *slowIssuer) Issue(ctx context.Context, host string) ([]byte, []byte, error) {
	time.Sleep(100 * time.Millisecond)
	return i.countingIssuer.Issue(ctx, host)
}

// serving returns the cert the running loader serves for the host, or nil.
func (h *manualTLS) serving() []byte {
	got, err := h.loader.GetCertificate(&tls.ClientHelloInfo{ServerName: manualHost})
	if err != nil {
		return nil
	}
	return got.Certificate[0]
}

// countGaps looks the host's cert up until the returned func is called,
// which returns how many lookups found none.
func (h *manualTLS) countGaps() (stop func() int) {
	done, gaps := make(chan struct{}), make(chan int)
	go func() {
		n := 0
		for {
			if h.serving() == nil {
				n++
			}
			select {
			case <-done:
				gaps <- n
				return
			case <-time.After(100 * time.Microsecond):
			}
		}
	}()
	return func() int { close(done); return <-gaps }
}

// Whatever makes a host change owner, it has a cert throughout, and ACME
// issues at most once in all.
func TestSharedHost_AChangeOfOwnerLeavesNoGap(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	good, goodKey := selfSignedFor(t, manualHost, 2, 7*24*time.Hour) // ACME would renew it
	second, secondKey := selfSigned(t, manualHost, 3)
	expired, expiredKey := selfSignedFor(t, manualHost, 4, -time.Minute)
	remove := func(name string) func(*manualTLS) {
		return func(h *manualTLS) {
			require.NoError(h.t, h.st.Delete(context.Background(), types.ResourceTypeService, "prod", name))
		}
	}
	web := func() *types.Service { return exposed("web", "/", acmeMode) }
	a := func() *types.Service { return exposed("a", "/a", manualMode("a-tls")) }
	b := func() *types.Service { return exposed("b", "/b", manualMode("b-tls")) }
	soon := func(d time.Duration) time.Time { return time.Now().Add(d) }

	for name, tc := range map[string]struct {
		svcs          []*types.Service
		setup         func(*manualTLS)
		before, after []byte // nil: made by setup, not checked
		change        func(*manualTLS)
		calls         int32
	}{
		"manual cert expires, ACME takes over": {
			svcs: []*types.Service{a(), web()}, after: issued, calls: 1,
			setup: func(h *manualTLS) {
				c, k := selfSignedBetween(h.t, manualHost, 5, soon(-time.Hour), soon(5*time.Second))
				h.put("a-tls", c, k)
			},
		},
		"manual cert expires, another manual one takes over": {
			svcs: []*types.Service{a(), b()}, after: second,
			setup: func(h *manualTLS) {
				c, k := selfSignedBetween(h.t, manualHost, 5, soon(-time.Hour), soon(5*time.Second))
				h.put("a-tls", c, k)
				h.put("b-tls", second, secondKey)
			},
		},
		"manual cert becomes valid": {
			svcs: []*types.Service{a(), web()}, before: issued, calls: 1,
			setup: func(h *manualTLS) {
				c, k := selfSignedBetween(h.t, manualHost, 5, soon(5*time.Second), soon(time.Hour))
				h.put("a-tls", c, k)
			},
		},
		"manual service deleted, ACME takes over": {
			svcs: []*types.Service{a(), web()}, before: good, change: remove("a"), after: issued, calls: 1,
			setup: func(h *manualTLS) { h.put("a-tls", good, goodKey) },
		},
		"manual service deleted, another manual one takes over": {
			svcs: []*types.Service{a(), b()}, before: good, change: remove("a"), after: second,
			setup: func(h *manualTLS) { h.put("a-tls", good, goodKey); h.put("b-tls", second, secondKey) },
		},
		"ACME service deleted, an expired manual cert is all there is": {
			svcs: []*types.Service{a(), web()}, before: issued, change: remove("web"), after: expired, calls: 1,
			setup: func(h *manualTLS) { h.put("a-tls", expired, expiredKey) },
		},
		"manual service added to an ACME host": {
			svcs: []*types.Service{web()}, before: issued, after: good, calls: 1,
			setup:  func(h *manualTLS) { h.put("a-tls", good, goodKey) },
			change: func(h *manualTLS) { h.add(a()) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			iss := &slowIssuer{countingIssuer{cert: issued, key: issuedKey}}
			h := openManualTLS(t, tc.svcs...)
			tc.setup(h)
			h.start(iss)
			is := func(want []byte) bool {
				got := h.serving()
				return got != nil && (want == nil || bytes.Equal(got, certDER(t, want)))
			}
			require.Eventually(t, func() bool { return is(tc.before) }, 10*time.Second, time.Millisecond)
			first := h.serving()
			gaps := h.countGaps()
			if tc.change != nil {
				tc.change(h)
			}
			assert.Eventually(t, func() bool { return is(tc.after) && !bytes.Equal(h.serving(), first) },
				20*time.Second, time.Millisecond)
			h.wait(20)
			assert.Zero(t, gaps(), "lookups that found no cert")
			assert.Equal(t, tc.calls, iss.calls.Load())
		})
	}
}

// Only one of the certs asked for on a shared host is served. The log names
// the services on both sides, once, and again when they change.
func TestSharedHost_NamesTheServicesThatDisagree(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	manual, manualKey := selfSigned(t, manualHost, 2)
	const msg = "ask for different certs"
	h := openManualTLS(t, exposed("a", "/a", manualMode("a-tls")), exposed("same", "/same", manualMode("a-tls")))
	h.put("a-tls", manual, manualKey)
	h.start(&countingIssuer{cert: issued, key: issuedKey})
	h.wait(5)
	assert.Empty(t, h.logs.matching(msg), "services that share a secret agree")

	other := exposed("web", "/", acmeMode)
	other.Namespace = "staging"
	h.add(other)
	h.wait(10)
	lines := h.logs.matching(msg)
	require.Len(t, lines, 1)
	assert.Regexp(t, `certFrom"?[:=]"?prod/a\b`, lines[0])
	assert.Regexp(t, `notUsedFrom"?[:=]"?staging/web\b`, lines[0])

	rotated, rotatedKey := selfSigned(t, manualHost, 3)
	h.put("a-tls", rotated, rotatedKey)
	h.wait(5)
	h.served(rotated, "after a rotation")
	assert.Len(t, h.logs.matching(msg), 1, "repeated after a rotation")

	h.drop("a-tls")
	h.wait(10)
	lines = h.logs.matching(msg)
	require.Len(t, lines, 2)
	assert.Regexp(t, `certFrom"?[:=]"?staging/web\b`, lines[1])
	assert.Contains(t, lines[1], "prod/a, prod/same")

	h.put("a-tls", manual, manualKey)
	h.wait(10)
	lines = h.logs.matching(msg)
	require.Len(t, lines, 3, "switching back")
	assert.Regexp(t, `certFrom"?[:=]"?prod/a\b`, lines[2])
}

// The secret appears while a pass reads it for the services that share it. The
// younger one must not count as the owner until the next pass.
func TestSharedHost_SecretAppearsDuringAPass(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	manual, manualKey := selfSigned(t, manualHost, 2)
	const msg = "ask for different certs"
	other := exposed("web", "/", acmeMode)
	other.Namespace = "staging"
	h := openManualTLS(t, exposed("a", "/a", manualMode("a-tls")), exposed("same", "/same", manualMode("a-tls")), other)
	var after atomic.Int64 // the pass after which to create it, or 0
	h.st.onSecretRead = func(_ string, err error) {
		// The first read that misses in a new pass is the older service's.
		pass := after.Load()
		if err == nil || pass == 0 || h.st.passes.Load() <= pass || !after.CompareAndSwap(pass, 0) {
			return
		}
		assert.NoError(t, h.secrets.Create(context.Background(), &types.Secret{Name: "a-tls", Namespace: "prod", Type: "static",
			Data: map[string]string{"tls.crt": string(manual), "tls.key": string(manualKey)}}))
	}
	h.start(&countingIssuer{cert: issued, key: issuedKey})
	h.wait(10)
	require.Len(t, h.logs.matching(msg), 1)

	after.Store(h.st.passes.Load())
	h.wait(10)
	require.Zero(t, after.Load(), "the secret was not created")
	h.served(manual, "after the secret appeared")
	lines := h.logs.matching(msg)
	require.Len(t, lines, 2)
	assert.Regexp(t, `certFrom"?[:=]"?prod/a\b`, lines[1])
}
