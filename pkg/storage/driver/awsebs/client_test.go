package awsebs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscfg "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
)

// These exercise the real sdkClient.volumeByTags against a fake EC2 endpoint
// (not the in-memory fakeEC2, which carries its own copy of the match logic).
// Each test isolates one guarantee so that removing the matching piece from
// volumeByTags — the exact-value re-check, NextToken paging, the dead-state
// skip, or the ambiguous-match refusal — turns that test red.

func matchTags() map[string]string {
	return map[string]string{tagRuneVolumeID: "data", tagRuneNS: "prod"}
}

type xmlVol struct {
	id, state string
	tags      map[string]string
}

// describeVolumesXML renders an EC2 (ec2query) DescribeVolumes response.
func describeVolumesXML(nextToken string, vols ...xmlVol) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	b.WriteString(`<DescribeVolumesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">`)
	b.WriteString(`<requestId>req</requestId><volumeSet>`)
	for _, v := range vols {
		b.WriteString(`<item><volumeId>` + v.id + `</volumeId><status>` + v.state + `</status><tagSet>`)
		for k, val := range v.tags {
			b.WriteString(`<item><key>` + k + `</key><value>` + val + `</value></item>`)
		}
		b.WriteString(`</tagSet></item>`)
	}
	b.WriteString(`</volumeSet>`)
	if nextToken != "" {
		b.WriteString(`<nextToken>` + nextToken + `</nextToken>`)
	}
	b.WriteString(`</DescribeVolumesResponse>`)
	return b.String()
}

func httpTestClient(ts *httptest.Server) *sdkClient {
	return &sdkClient{
		clients: make(map[string]*ec2.Client),
		loadConfig: func(ctx context.Context, optFns ...func(*awscfg.LoadOptions) error) (aws.Config, error) {
			return aws.Config{
				Region:       "eu-west-2",
				Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
				BaseEndpoint: aws.String(ts.URL),
			}, nil
		},
	}
}

func ebsTestCtx() context.Context {
	return withAWS(context.Background(), awsParams{region: "eu-west-2", accessKeyID: "test", secretAccessKey: "test"})
}

func serveEC2(t *testing.T, h http.HandlerFunc) *sdkClient {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return httpTestClient(ts)
}

func respondXML(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/xml")
	_, _ = io.WriteString(w, body)
}

// Exactly one live volume that really matches is adopted.
func TestVolumeByTags_SingleMatchReturned(t *testing.T) {
	c := serveEC2(t, func(w http.ResponseWriter, r *http.Request) {
		respondXML(w, describeVolumesXML("", xmlVol{"vol-1", "available", matchTags()}))
	})
	v, err := c.volumeByTags(ebsTestCtx(), matchTags())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v.ID != "vol-1" {
		t.Fatalf("got %q, want vol-1", v.ID)
	}
}

// An EC2 tag filter treats * and ? as wildcards, so a returned volume need not
// carry the literal tag we asked for. Red if the exact re-check is gone.
func TestVolumeByTags_WildcardFalsePositiveSkipped(t *testing.T) {
	c := serveEC2(t, func(w http.ResponseWriter, r *http.Request) {
		respondXML(w, describeVolumesXML("", xmlVol{"vol-x", "available",
			map[string]string{tagRuneVolumeID: "data-2", tagRuneNS: "prod"}}))
	})
	if _, err := c.volumeByTags(ebsTestCtx(), matchTags()); !errors.Is(err, errNotFound) {
		t.Fatalf("got %v, want errNotFound (tag value differs, must be re-checked)", err)
	}
}

// A deleting/deleted/error volume must not block re-provisioning. Red if any
// state is dropped from the skip switch.
func TestVolumeByTags_DeadVolumeSkipped(t *testing.T) {
	for _, state := range []string{"deleting", "deleted", "error"} {
		t.Run(state, func(t *testing.T) {
			c := serveEC2(t, func(w http.ResponseWriter, r *http.Request) {
				respondXML(w, describeVolumesXML("", xmlVol{"vol-dead", state, matchTags()}))
			})
			if _, err := c.volumeByTags(ebsTestCtx(), matchTags()); !errors.Is(err, errNotFound) {
				t.Fatalf("got %v, want errNotFound (%s volume must be skipped)", err, state)
			}
		})
	}
}

// The only match is on the second page. Red if NextToken paging is gone (the
// loop stops after page 1 and returns errNotFound).
func TestVolumeByTags_WalksAllPages(t *testing.T) {
	c := serveEC2(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("NextToken") == "page2" {
			respondXML(w, describeVolumesXML("", xmlVol{"vol-2", "available", matchTags()}))
			return
		}
		respondXML(w, describeVolumesXML("page2")) // empty first page
	})
	v, err := c.volumeByTags(ebsTestCtx(), matchTags())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if v.ID != "vol-2" {
		t.Fatalf("got %q, want vol-2 from page 2", v.ID)
	}
}

// Two real, live matches must be refused, not resolved to one. Red if the >1
// case returns matches[0]. The error names every id and the way out.
func TestVolumeByTags_AmbiguousMatchRefused(t *testing.T) {
	c := serveEC2(t, func(w http.ResponseWriter, r *http.Request) {
		respondXML(w, describeVolumesXML("",
			xmlVol{"vol-a", "available", matchTags()},
			xmlVol{"vol-b", "in-use", matchTags()}))
	})
	_, err := c.volumeByTags(ebsTestCtx(), matchTags())
	if !errors.Is(err, errAmbiguousMatch) {
		t.Fatalf("got %v, want errAmbiguousMatch", err)
	}
	// The client describes the ambiguity by the tags and the matching ids; the
	// operator-facing recovery command (which needs the Name) is added by the
	// driver, so it is asserted there, not here.
	for _, frag := range []string{"vol-a", "vol-b", "data", "prod"} {
		if !strings.Contains(err.Error(), frag) {
			t.Fatalf("error %q missing %q", err.Error(), frag)
		}
	}
}
