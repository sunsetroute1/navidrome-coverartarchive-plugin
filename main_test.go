package main

import (
	"regexp"
	"strings"
	"testing"

	"github.com/navidrome/navidrome/plugins/pdk/go/host"
	"github.com/navidrome/navidrome/plugins/pdk/go/metadata"
	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Same pattern Navidrome 0.65 uses to find the token (plugins/capabilities.go).
var retryLaterRe = regexp.MustCompile(`\bagent\(retry_later(?::(\d+))?\)`)

const (
	mbSearch = "https://musicbrainz.org/ws/2/release-group/"
	caaRG    = "https://coverartarchive.org/release-group/"
	caaRel   = "https://coverartarchive.org/release/"
	caaBody  = `{"images":[{"front":true,"image":"https://x/full.jpg","thumbnails":{"250":"https://x/250.jpg"}}]}`
)

// reply makes every request whose URL starts with prefix answer with the given response.
func reply(prefix string, status int32, headers map[string]string, body string) {
	host.HTTPMock.On("Send", mock.MatchedBy(func(r host.HTTPRequest) bool {
		return strings.HasPrefix(r.URL, prefix)
	})).Return(&host.HTTPResponse{StatusCode: status, Headers: headers, Body: []byte(body)}, nil)
}

func TestNoMusicBrainzMatchIsEmptyNotError(t *testing.T) {
	host.HTTPMock.ExpectedCalls = nil
	reply(mbSearch, 200, nil, `{"release-groups":[]}`)
	resp, err := lookup2(t, metadata.AlbumRequest{Name: "Nope", Artist: "Nobody"})
	require.NoError(t, err)
	require.Empty(t, resp.Images)
}

func TestCAA404IsEmptyNotError(t *testing.T) {
	host.HTTPMock.ExpectedCalls = nil
	reply(mbSearch, 200, nil, `{"release-groups":[{"id":"rg1","title":"A"}]}`)
	reply(caaRG, 404, nil, "Not Found")
	resp, err := lookup2(t, metadata.AlbumRequest{Name: "A", Artist: "B"})
	require.NoError(t, err)
	require.Empty(t, resp.Images)
}

func TestCAAWithoutImagesIsEmptyNotError(t *testing.T) {
	host.HTTPMock.ExpectedCalls = nil
	reply(mbSearch, 200, nil, `{"release-groups":[{"id":"rg1","title":"A"}]}`)
	reply(caaRG, 200, nil, `{"images":[]}`)
	resp, err := lookup2(t, metadata.AlbumRequest{Name: "A", Artist: "B"})
	require.NoError(t, err)
	require.Empty(t, resp.Images)
}

func TestEmptyNameIsEmptyNotError(t *testing.T) {
	host.HTTPMock.ExpectedCalls = nil // any HTTP call would panic: no expectation
	resp, err := lookup2(t, metadata.AlbumRequest{})
	require.NoError(t, err)
	require.Empty(t, resp.Images)
}

func TestBusyIsRetryLater(t *testing.T) {
	cases := []struct {
		name    string
		status  int32
		headers map[string]string
		secs    string
	}{
		{"503 with Retry-After", 503, map[string]string{"Retry-After": "30"}, "30"},
		{"429 without header", 429, nil, "60"},
		{"503 with a date", 503, map[string]string{"Retry-After": "Wed, 21 Oct 2026 07:28:00 GMT"}, "60"},
	}
	for _, c := range cases {
		t.Run("search "+c.name, func(t *testing.T) {
			host.HTTPMock.ExpectedCalls = nil
			reply(mbSearch, c.status, c.headers, "busy")
			_, err := lookup2(t, metadata.AlbumRequest{Name: "A", Artist: "B"})
			require.Error(t, err)
			m := retryLaterRe.FindStringSubmatch(err.Error())
			require.NotNil(t, m, err.Error())
			require.Equal(t, c.secs, m[1])
		})
	}
	t.Run("CAA busy", func(t *testing.T) {
		host.HTTPMock.ExpectedCalls = nil
		reply(mbSearch, 200, nil, `{"release-groups":[{"id":"rg1","title":"A"}]}`)
		reply(caaRG, 503, nil, "busy")
		_, err := lookup2(t, metadata.AlbumRequest{Name: "A", Artist: "B"})
		require.Error(t, err)
		require.Regexp(t, retryLaterRe, err.Error())
	})
	t.Run("busy at the MBID step does not fall through to the search", func(t *testing.T) {
		host.HTTPMock.ExpectedCalls = nil // a search call would panic: no expectation
		reply(caaRel, 503, nil, "busy")
		_, err := lookup2(t, metadata.AlbumRequest{Name: "A", Artist: "B", MBID: "m1"})
		require.Error(t, err)
		require.Regexp(t, retryLaterRe, err.Error())
	})
}

func TestOtherFailuresStayErrorsWithTheirCause(t *testing.T) {
	host.HTTPMock.ExpectedCalls = nil
	reply(mbSearch, 500, nil, "oops")
	_, err := lookup2(t, metadata.AlbumRequest{Name: "A", Artist: "B"})
	require.ErrorContains(t, err, "http status 500")
	require.NotRegexp(t, retryLaterRe, err.Error())

	host.HTTPMock.ExpectedCalls = nil
	reply(mbSearch, 200, nil, "not json")
	_, err = lookup2(t, metadata.AlbumRequest{Name: "A", Artist: "B"})
	require.ErrorContains(t, err, "parse json")
}

func TestMBIDMissFallsBackToSearch(t *testing.T) {
	host.HTTPMock.ExpectedCalls = nil
	reply(caaRel+"m1", 404, nil, "")
	reply(caaRG+"m1", 404, nil, "")
	reply(mbSearch, 200, nil, `{"release-groups":[{"id":"rg1","title":"A"}]}`)
	reply(caaRG+"rg1", 200, nil, caaBody)
	resp, err := lookup2(t, metadata.AlbumRequest{Name: "A", Artist: "B", MBID: "m1"})
	require.NoError(t, err)
	require.Len(t, resp.Images, 2)
}

func TestHit(t *testing.T) {
	host.HTTPMock.ExpectedCalls = nil
	reply(mbSearch, 200, nil, `{"release-groups":[{"id":"rg1","title":"A"}]}`)
	reply(caaRG, 200, nil, caaBody)
	resp, err := lookup2(t, metadata.AlbumRequest{Name: "A", Artist: "B"})
	require.NoError(t, err)
	require.Equal(t, []metadata.ImageInfo{{URL: "https://x/250.jpg", Size: 250}, {URL: "https://x/full.jpg", Size: 0}}, resp.Images)
}

// lookup2 runs GetAlbumImages with the HTTP expectations the test has set up. A request
// without an expectation panics in the mock, which is how tests assert "no such call".
func lookup2(t *testing.T, req metadata.AlbumRequest) (*metadata.AlbumImagesResponse, error) {
	t.Helper()
	pdk.PDKMock.ExpectedCalls = nil
	pdk.PDKMock.On("Log", mock.Anything, mock.Anything).Return()
	return (&caaPlugin{}).GetAlbumImages(req)
}
