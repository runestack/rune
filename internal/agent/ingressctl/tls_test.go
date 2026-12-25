package ingressctl

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
)

func TestPickManual(t *testing.T) {
	now := time.Now()
	src := func(name string, edit ...func(*manualSource)) *manualSource {
		s := &manualSource{source: name, secret: &types.Secret{}, pair: manualPair{version: 2, until: now.Add(time.Hour)}}
		for _, e := range edit {
			e(s)
		}
		return s
	}
	bad := func(s *manualSource) { s.pair.err = errors.New("mismatch") }
	expired := func(s *manualSource) { s.pair.until = now.Add(-time.Hour) }
	early := func(s *manualSource) { s.pair.from = now.Add(time.Hour) }
	unread := func(s *manualSource) { s.pair, s.secret, s.unread = manualPair{}, nil, true }
	unreadable := func(s *manualSource) { s.secret = nil } // read before
	ownedBy := func(name string, version int) tlsOwner { return tlsOwner{source: name, version: version} }

	for name, tc := range map[string]struct {
		sources []*manualSource
		have    tlsOwner
		acme    bool
		want    string
		hold    bool
	}{
		"oldest usable":                         {sources: []*manualSource{src("a"), src("b")}, want: "a"},
		"usable beats an older expired one":     {sources: []*manualSource{src("a", expired), src("b")}, acme: true, want: "b"},
		"expired leaves the host to ACME":       {sources: []*manualSource{src("a", expired)}, acme: true},
		"expired is served without ACME":        {sources: []*manualSource{src("a", bad), src("b", expired), src("c", expired)}, want: "b"},
		"not valid yet leaves the host to ACME": {sources: []*manualSource{src("a", early)}, acme: true},
		"not valid yet loses to a younger one":  {sources: []*manualSource{src("a", early), src("b")}, want: "b"},
		"all bad":                               {sources: []*manualSource{src("a", bad)}},
		"older unread holds":                    {sources: []*manualSource{src("a", unread), src("b")}, want: "b", hold: true},
		"older unread, owner rotated":           {sources: []*manualSource{src("a", unread), src("b")}, have: ownedBy("b", 1), want: "b"},
		"younger unread does not matter":        {sources: []*manualSource{src("a"), src("b", unread)}, want: "a"},
		"unread keeps ACME out":                 {sources: []*manualSource{src("a", unread)}, acme: true, hold: true},
		"unread keeps an expired one out":       {sources: []*manualSource{src("a", expired), src("b", unread)}, hold: true},
		"unreadable owner stays":                {sources: []*manualSource{src("a", unreadable)}, have: ownedBy("a", 2), acme: true, want: "a"},
		"unreadable cannot take over":           {sources: []*manualSource{src("a", bad), src("b", unreadable)}, have: ownedBy("a", 1), want: "b", hold: true},
		"unreadable expired cannot take over":   {sources: []*manualSource{src("a", unreadable, expired)}, have: tlsOwner{acme: true}, want: "a", hold: true},
		"unreadable expired owner stays":        {sources: []*manualSource{src("a", unreadable, expired)}, have: ownedBy("a", 2), want: "a"},
	} {
		t.Run(name, func(t *testing.T) {
			got, hold := pickManual(tc.sources, tc.have, tc.acme, now)
			gotName := ""
			if got != nil {
				gotName = got.source
			}
			assert.Equal(t, tc.want, gotName)
			assert.Equal(t, tc.hold, hold)
		})
	}
}

type countingGetter map[string]int

func (g countingGetter) Get(_ context.Context, namespace, name string) (*types.Secret, error) {
	g[namespace+"/"+name]++
	if name == "missing" {
		return nil, errors.New("missing")
	}
	return &types.Secret{Namespace: namespace, Name: name}, nil
}

func TestOnceGetter(t *testing.T) {
	reads := countingGetter{}
	g := onceGetter{from: reads, read: map[string]secretRead{}}
	for range 2 {
		for _, namespace := range []string{"prod", "staging"} {
			secret, err := g.Get(context.Background(), namespace, "tls")
			assert.NoError(t, err)
			assert.Equal(t, namespace, secret.Namespace, "the other namespace's secret")
		}
		_, err := g.Get(context.Background(), "prod", "missing")
		assert.Error(t, err)
	}
	assert.Equal(t, countingGetter{"prod/tls": 1, "staging/tls": 1, "prod/missing": 1}, reads)
}
