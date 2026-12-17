// Cover Art Archive plugin for Navidrome.
//
// Resolves album cover art by looking up releases on MusicBrainz and fetching
// images from the Cover Art Archive (CAA). Navidrome calls this agent when it
// needs album art; which agents run and in what order is controlled by the
// Agents list in navidrome.toml (first successful hit wins).
//
// Build with (standard Go 1.24+):
//
//	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o plugin.wasm .
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/navidrome/navidrome/plugins/pdk/go/host"
	"github.com/navidrome/navidrome/plugins/pdk/go/metadata"
	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
)

// MusicBrainz requires a descriptive User-Agent with contact info, otherwise it
// rate-limits or blocks the request.
const userAgent = "navidrome-coverartarchive-plugin/1.0.0 ( https://github.com/sunsetroute1/navidrome-coverartarchive-plugin )"

type caaPlugin struct{}

func init() {
	metadata.Register(&caaPlugin{})
}

var _ metadata.AlbumImagesProvider = (*caaPlugin)(nil)

// ---- MusicBrainz search response ----

type mbReleaseGroupSearch struct {
	ReleaseGroups []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	} `json:"release-groups"`
}

// ---- Cover Art Archive response ----

type caaResponse struct {
	Images []caaImage `json:"images"`
}

type caaImage struct {
	Front      bool              `json:"front"`
	Image      string            `json:"image"`
	Types      []string          `json:"types"`
	Thumbnails map[string]string `json:"thumbnails"`
}

// errMiss means the album is definitively not there (not in MusicBrainz, or no art
// in CAA). GetAlbumImages answers it with an empty response, not an error, so
// Navidrome neither counts it against this agent nor retries the album.
var errMiss = errors.New("not found")

// defaultRetrySeconds is used when a busy answer has no usable Retry-After. MusicBrainz
// allows about 1 request/second and answers 503 beyond that; a minute is also Navidrome's
// own default pause for an agent.
const defaultRetrySeconds = 60

// retryLater builds the error Navidrome 0.65+ reads as "back off": the text holds the
// token agent(retry_later:<seconds>) (plugins/capabilities.go in Navidrome). Retry-After
// is used when it is a whole number of seconds.
func retryLater(status int32, retryAfter string) error {
	secs := defaultRetrySeconds
	if n, err := strconv.Atoi(retryAfter); err == nil && n > 0 {
		secs = n
	}
	return fmt.Errorf("agent(retry_later:%d): http status %d, server busy", secs, status)
}

// httpGetJSON performs a GET via Navidrome's HTTP host service and decodes JSON.
func httpGetJSON(u string, v any) (int, error) {
	resp, err := host.HTTPSend(host.HTTPRequest{
		Method: "GET",
		URL:    u,
		Headers: map[string]string{
			"Accept":     "application/json",
			"User-Agent": userAgent,
		},
		TimeoutMs: 10000,
	})
	if err != nil {
		return 0, err
	}
	switch resp.StatusCode {
	case 200:
	case 404:
		return 404, errMiss
	case 429, 503:
		return int(resp.StatusCode), retryLater(resp.StatusCode, resp.Headers["Retry-After"])
	default:
		return int(resp.StatusCode), fmt.Errorf("http status %d", resp.StatusCode)
	}
	if v != nil {
		if err := json.Unmarshal(resp.Body, v); err != nil {
			return int(resp.StatusCode), fmt.Errorf("parse json: %w", err)
		}
	}
	return int(resp.StatusCode), nil
}

// lucene escapes characters that are significant inside a quoted MusicBrainz
// (Lucene) query phrase.
func lucene(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
}

// resolveReleaseGroupMBID searches MusicBrainz for the best release-group match.
func resolveReleaseGroupMBID(name, artist string) (string, error) {
	if name == "" {
		return "", errMiss
	}
	q := fmt.Sprintf(`releasegroup:"%s"`, lucene(name))
	if artist != "" {
		q += fmt.Sprintf(` AND artist:"%s"`, lucene(artist))
	}
	u := "https://musicbrainz.org/ws/2/release-group/?fmt=json&limit=5&query=" + url.QueryEscape(q)

	var res mbReleaseGroupSearch
	if _, err := httpGetJSON(u, &res); err != nil {
		return "", err
	}
	if len(res.ReleaseGroups) == 0 {
		return "", errMiss
	}
	return res.ReleaseGroups[0].ID, nil
}

// caaFetch queries the Cover Art Archive for a release or release-group MBID and
// returns the front cover in the sizes CAA provides.
func caaFetch(kind, mbid string) (*metadata.AlbumImagesResponse, error) {
	u := fmt.Sprintf("https://coverartarchive.org/%s/%s", kind, mbid)

	var res caaResponse
	if _, err := httpGetJSON(u, &res); err != nil {
		return nil, err
	}

	var chosen *caaImage
	for i := range res.Images {
		if res.Images[i].Front {
			chosen = &res.Images[i]
			break
		}
	}
	if chosen == nil && len(res.Images) > 0 {
		chosen = &res.Images[0]
	}
	if chosen == nil {
		return nil, errMiss
	}

	images := buildImageList(chosen)
	if len(images) == 0 {
		return nil, errMiss
	}
	return &metadata.AlbumImagesResponse{Images: images}, nil
}

// buildImageList turns a CAA image entry into Navidrome ImageInfo entries. CAA
// exposes fixed-size thumbnails plus the full-resolution original (Size 0 tells
// Navidrome this is the largest available).
func buildImageList(img *caaImage) []metadata.ImageInfo {
	var out []metadata.ImageInfo
	for _, t := range []struct {
		key  string
		size int32
	}{{"250", 250}, {"500", 500}, {"1200", 1200}} {
		if u, ok := img.Thumbnails[t.key]; ok && u != "" {
			out = append(out, metadata.ImageInfo{URL: u, Size: t.size})
		}
	}
	if img.Image != "" {
		out = append(out, metadata.ImageInfo{URL: img.Image, Size: 0})
	}
	return out
}

// GetAlbumImages resolves cover art for an album. It first tries any MBID
// Navidrome already knows (as a release, then as a release-group), and finally
// falls back to a MusicBrainz search by album + artist name.
func (*caaPlugin) GetAlbumImages(req metadata.AlbumRequest) (*metadata.AlbumImagesResponse, error) {
	pdk.Log(pdk.LogDebug, fmt.Sprintf("CAA GetAlbumImages: name=%q artist=%q mbid=%q", req.Name, req.Artist, req.MBID))

	if req.MBID != "" {
		// Only a definitive miss falls through; a busy or failed answer is returned as is.
		resp, err := caaFetch("release", req.MBID)
		if err == nil {
			pdk.Log(pdk.LogInfo, fmt.Sprintf("CAA: art via release MBID %s (%d urls)", req.MBID, len(resp.Images)))
			return resp, nil
		}
		if !errors.Is(err, errMiss) {
			return nil, err
		}
		resp, err = caaFetch("release-group", req.MBID)
		if err == nil {
			pdk.Log(pdk.LogInfo, fmt.Sprintf("CAA: art via release-group MBID %s (%d urls)", req.MBID, len(resp.Images)))
			return resp, nil
		}
		if !errors.Is(err, errMiss) {
			return nil, err
		}
		pdk.Log(pdk.LogDebug, fmt.Sprintf("CAA: MBID %s had no art, falling back to search", req.MBID))
	}

	rgID, err := resolveReleaseGroupMBID(req.Name, req.Artist)
	if errors.Is(err, errMiss) {
		pdk.Log(pdk.LogInfo, fmt.Sprintf("CAA: no MusicBrainz match for %q / %q", req.Name, req.Artist))
		return &metadata.AlbumImagesResponse{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("MusicBrainz search: %w", err)
	}

	resp, err := caaFetch("release-group", rgID)
	if errors.Is(err, errMiss) {
		pdk.Log(pdk.LogInfo, fmt.Sprintf("CAA: no cover art for release-group %s", rgID))
		return &metadata.AlbumImagesResponse{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("Cover Art Archive: %w", err)
	}
	pdk.Log(pdk.LogInfo, fmt.Sprintf("CAA: art via searched release-group %s (%d urls)", rgID, len(resp.Images)))
	return resp, nil
}

// main is required by the WASM reactor build; registration happens in init.
func main() {}
