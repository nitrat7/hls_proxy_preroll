// SSAI prototype: per-request HLS preroll splicing with URL-encoded PDT anchor.
//
// Mimics the schema observed on sportschau-radio.ard-mcdn.de:
//   - /master.m3u8 fetches upstream master, rewrites variant URIs to
//     /v/<idx>_<wallclock>.m3u8 where wallclock is the master-generation time.
//   - /v/<idx>_<token>.m3u8 fetches the underlying upstream variant, then
//     splices the preroll segment at PDT = token - offset, between two
//     EXT-X-DISCONTINUITY tags.
//
// No session store, no JWT, no redirect. The URL is the session.
//
// Usage:
//   go run main.go
//   go run main.go -v
//   go run main.go -master https://other.example.com/master.m3u8 -preroll https://x/preroll.ts -preroll-dur 4.0
//
// Test:
//   curl -i http://localhost:8080/master.m3u8
//   ffplay http://localhost:8080/master.m3u8
//   vlc    http://localhost:8080/master.m3u8

package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const VERSION = "v0.6.0 (2026-05-14 - true preroll: player enters at preroll start, lead-in configurable)"

var (
	listenAddr     = flag.String("listen", ":8080", "listen address")
	upstreamMaster = flag.String("master", "https://wdrhf.akamaized.net/hls/live/2027955/1live/master.m3u8", "upstream master playlist URL")
	prerollAsset   = flag.String("preroll", "https://sportschau-radio.ard-mcdn.de/plogo/preroll4sec96k.ts", "preroll segment URL")
	prerollDur     = flag.Float64("preroll-dur", 4.0, "preroll duration in seconds")
	prerollOffset  = flag.Int64("offset", 12, "preroll PDT anchor offset from URL wallclock, in seconds (anchor = token - offset)")
	fallbackMid    = flag.Bool("fallback", true, "if PDT-based anchor can't be located, insert in the middle of the segment list")
	leadIn         = flag.Float64("lead-in", 0, "seconds of live to play BEFORE the preroll (0 = true preroll, e.g. 4 = ARD-style mid-roll with live lead-in)")
	verbose        = flag.Bool("v", false, "verbose logging")
)

// -------- Variant store: maps an integer index to the upstream variant URL --------

type variantStore struct {
	sync.Mutex
	urls []string
}

func (s *variantStore) indexOf(u string) int {
	s.Lock()
	defer s.Unlock()
	for i, x := range s.urls {
		if x == u {
			return i
		}
	}
	s.urls = append(s.urls, u)
	return len(s.urls) - 1
}

func (s *variantStore) get(i int) (string, bool) {
	s.Lock()
	defer s.Unlock()
	if i < 0 || i >= len(s.urls) {
		return "", false
	}
	return s.urls[i], true
}

func (s *variantStore) snapshot() []string {
	s.Lock()
	defer s.Unlock()
	out := make([]string, len(s.urls))
	copy(out, s.urls)
	return out
}

var store variantStore

// -------- Main --------

func main() {
	flag.Parse()

	http.HandleFunc("/master.m3u8", handleMaster)
	http.HandleFunc("/v/", handleVariant)
	http.HandleFunc("/raw/", handleRaw)
	http.HandleFunc("/debug", handleDebug)

	log.Printf("================================================")
	log.Printf(" SSAI prototype stitcher")
	log.Printf(" %s", VERSION)
	log.Printf("================================================")
	log.Printf(" listening on:  http://localhost%s", *listenAddr)
	log.Printf(" master:        %s", *upstreamMaster)
	log.Printf(" preroll:       %s (%.3fs)", *prerollAsset, *prerollDur)
	log.Printf(" anchor offset: T_url - %ds", *prerollOffset)
	log.Printf(" fallback mid:  %v", *fallbackMid)
	log.Printf("")
	log.Printf(" Test with:")
	log.Printf("   curl -s http://localhost%s/master.m3u8", *listenAddr)
	log.Printf("   ffplay -loglevel warning http://localhost%s/master.m3u8", *listenAddr)
	log.Printf("================================================")

	log.Fatal(http.ListenAndServe(*listenAddr, nil))
}

// -------- HTTP helpers --------

var httpClient = &http.Client{Timeout: 5 * time.Second}

func fetchURL(u string) ([]byte, error) {
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("User-Agent", "ssai-stitcher-proto/1.0")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("upstream %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return io.ReadAll(resp.Body)
}

var uriAttrRe = regexp.MustCompile(`URI="([^"]+)"`)

func resolveURI(base *url.URL, ref string) string {
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		return ref
	}
	u, err := base.Parse(ref)
	if err != nil {
		return ref
	}
	return u.String()
}

func setManifestHeaders(w http.ResponseWriter, ttl int) {
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("X-Stitcher-Version", VERSION)
	if ttl > 0 {
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", ttl))
	} else {
		w.Header().Set("Cache-Control", "no-store")
	}
}

// -------- /master.m3u8 handler --------

func handleMaster(w http.ResponseWriter, r *http.Request) {
	body, err := fetchURL(*upstreamMaster)
	if err != nil {
		http.Error(w, "master fetch: "+err.Error(), 502)
		log.Printf("master fetch error: %v", err)
		return
	}
	base, err := url.Parse(*upstreamMaster)
	if err != nil {
		http.Error(w, "bad upstream URL", 500)
		return
	}
	wallclock := time.Now().Unix()

	var out strings.Builder
	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	scanner.Buffer(make([]byte, 0, 1<<20), 1<<20)

	prevWasStreamInf := false

	for scanner.Scan() {
		line := scanner.Text()
		trim := strings.TrimSpace(line)

		switch {
		case (strings.HasPrefix(trim, "#EXT-X-MEDIA:") || strings.HasPrefix(trim, "#EXT-X-I-FRAME-STREAM-INF:")) && strings.Contains(trim, "URI="):
			line = uriAttrRe.ReplaceAllStringFunc(line, func(m string) string {
				inner := uriAttrRe.FindStringSubmatch(m)
				if len(inner) < 2 {
					return m
				}
				abs := resolveURI(base, inner[1])
				idx := store.indexOf(abs)
				return fmt.Sprintf(`URI="v/%d_%d.m3u8"`, idx, wallclock)
			})
			prevWasStreamInf = false

		case strings.HasPrefix(trim, "#EXT-X-STREAM-INF:"):
			prevWasStreamInf = true
			out.WriteString(line + "\n")
			continue

		case prevWasStreamInf && trim != "" && !strings.HasPrefix(trim, "#"):
			abs := resolveURI(base, trim)
			idx := store.indexOf(abs)
			line = fmt.Sprintf("v/%d_%d.m3u8", idx, wallclock)
			prevWasStreamInf = false

		default:
			prevWasStreamInf = false
		}
		out.WriteString(line + "\n")
	}

	if *verbose {
		log.Printf("master: wallclock=%d, %d variants in store", wallclock, len(store.snapshot()))
	}

	setManifestHeaders(w, 0)
	io.WriteString(w, out.String())
}

// -------- /v/<idx>_<token>.m3u8 handler --------

var variantPathRe = regexp.MustCompile(`^/v/(\d+)_(\d+)\.m3u8$`)

func handleVariant(w http.ResponseWriter, r *http.Request) {
	m := variantPathRe.FindStringSubmatch(r.URL.Path)
	if m == nil {
		http.NotFound(w, r)
		return
	}
	idx, _ := strconv.Atoi(m[1])
	token, _ := strconv.ParseInt(m[2], 10, 64)

	upstreamURL, ok := store.get(idx)
	if !ok {
		http.NotFound(w, r)
		log.Printf("variant: idx %d unknown (stale master?)", idx)
		return
	}
	body, err := fetchURL(upstreamURL)
	if err != nil {
		http.Error(w, "variant upstream: "+err.Error(), 502)
		log.Printf("variant fetch error: %v", err)
		return
	}
	base, _ := url.Parse(upstreamURL)
	anchor := time.Unix(token-*prerollOffset, 0)

	stitched, inserted, segCount := spliceManifest(string(body), base, anchor, *prerollAsset, *prerollDur, *fallbackMid, *leadIn)

	if *verbose {
		age := time.Since(time.Unix(token, 0))
		log.Printf("variant: idx=%d age=%.1fs segments=%d preroll=%v", idx, age.Seconds(), segCount, inserted)
	}

	setManifestHeaders(w, 1)
	io.WriteString(w, stitched)
}

// -------- /debug --------

func handleDebug(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "SSAI prototype debug\n")
	fmt.Fprintf(w, "Now: %s (epoch %d)\n", time.Now().Format(time.RFC3339), time.Now().Unix())
	fmt.Fprintf(w, "\nVariant store:\n")
	for i, u := range store.snapshot() {
		fmt.Fprintf(w, "  [%d] %s\n", i, u)
	}
}

// -------- /raw/<idx>.m3u8 — passthrough of the upstream variant, unstitched --------

var rawPathRe = regexp.MustCompile(`^/raw/(\d+)\.m3u8$`)

func handleRaw(w http.ResponseWriter, r *http.Request) {
	m := rawPathRe.FindStringSubmatch(r.URL.Path)
	if m == nil {
		http.NotFound(w, r)
		return
	}
	idx, _ := strconv.Atoi(m[1])
	upstreamURL, ok := store.get(idx)
	if !ok {
		http.NotFound(w, r)
		return
	}
	body, err := fetchURL(upstreamURL)
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Write(body)
}

// -------- Manifest splicing --------

type segInfo struct {
	pdt            time.Time
	duration       float64
	hasExplicitPDT bool
}

func parseDuration(line string) float64 {
	s := strings.TrimPrefix(line, "#EXTINF:")
	if end := strings.IndexByte(s, ','); end >= 0 {
		s = s[:end]
	}
	d, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return d
}

func parsePDT(line string) time.Time {
	s := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"))
	for _, f := range []string{
		"2006-01-02T15:04:05.999Z07:00",
		"2006-01-02T15:04:05Z07:00",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(f, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func spliceManifest(body string, base *url.URL, anchor time.Time, prerollURL string, prerollDur float64, fallback bool, leadIn float64) (string, bool, int) {
	lines := strings.Split(body, "\n")

	// First pass: collect segments (in order, one entry per URI line)
	var segments []segInfo
	var pendingDur float64
	var pendingPDT time.Time
	var pendingExplicit bool

	for _, line := range lines {
		trim := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trim, "#EXTINF:"):
			pendingDur = parseDuration(trim)
		case strings.HasPrefix(trim, "#EXT-X-PROGRAM-DATE-TIME:"):
			pendingPDT = parsePDT(trim)
			pendingExplicit = true
		case trim == "" || strings.HasPrefix(trim, "#"):
			// other tags, ignored for segment list
		default:
			if pendingDur > 0 {
				segments = append(segments, segInfo{
					pdt:            pendingPDT,
					duration:       pendingDur,
					hasExplicitPDT: pendingExplicit,
				})
				pendingDur = 0
				pendingPDT = time.Time{}
				pendingExplicit = false
			}
		}
	}

	// Forward-fill PDT: most live manifests have an explicit PDT only on the
	// first segment. Compute implicit PDT for subsequent segments.
	var lastExplicitPDT time.Time
	lastExplicitIdx := -1
	for i := range segments {
		if !segments[i].pdt.IsZero() {
			lastExplicitPDT = segments[i].pdt
			lastExplicitIdx = i
		} else if !lastExplicitPDT.IsZero() {
			d := 0.0
			for j := lastExplicitIdx; j < i; j++ {
				d += segments[j].duration
			}
			segments[i].pdt = lastExplicitPDT.Add(time.Duration(d * float64(time.Second)))
		}
	}

	// Locate the segment whose PDT range contains the anchor
	insertAfter := -1
	if !anchor.IsZero() {
		for i, seg := range segments {
			if seg.pdt.IsZero() {
				continue
			}
			segEnd := seg.pdt.Add(time.Duration(seg.duration * float64(time.Second)))
			if !anchor.Before(seg.pdt) && anchor.Before(segEnd) {
				insertAfter = i
				break
			}
		}
	}

	// Fallback: drop the preroll in the middle of the segment list
	if insertAfter < 0 && fallback && len(segments) > 0 {
		insertAfter = len(segments) / 2
	}

	// Compute EXT-X-START offset.
	//
	// Manifest structure around the splice point:
	//   seg_X.ts                  <- splice-anchor segment (Live)
	//   #EXT-X-DISCONTINUITY
	//   preroll.ts                <- preroll begins HERE
	//   #EXT-X-DISCONTINUITY
	//   seg_X+1.ts
	//
	// For a TRUE preroll (preroll first, then live), the player must enter
	// at the preroll's start, NOT at seg_X.ts. PRECISE=YES guarantees the
	// player skips into the exact position without playing prior samples.
	//
	// We add a tiny epsilon (1ms) so the position is unambiguously inside
	// the preroll segment, not on the boundary (where players may pick the
	// previous segment).
	//
	// `leadIn` lets you reintroduce live-before-preroll (ARD-style mid-roll
	// behavior). leadIn=0 means true preroll.
	const startEpsilon = 0.001
	startOffset := 0.0
	if insertAfter >= 0 && len(segments) > 0 {
		spliceSeg := segments[insertAfter]
		lastSeg := segments[len(segments)-1]
		if !spliceSeg.pdt.IsZero() && !lastSeg.pdt.IsZero() {
			// Preroll begins at the end of the splice-anchor segment.
			prerollStart := spliceSeg.pdt.Add(time.Duration(spliceSeg.duration * float64(time.Second)))
			// Post-splice live edge = upstream live edge + prerollDur (timeline grows by the splice).
			liveEdge := lastSeg.pdt.Add(time.Duration(lastSeg.duration * float64(time.Second)))
			postSpliceEdge := liveEdge.Add(time.Duration(prerollDur * float64(time.Second)))
			// Distance from the new live edge back to where preroll begins.
			dist := postSpliceEdge.Sub(prerollStart).Seconds()
			// leadIn shifts the player back into the live-before-preroll.
			// Epsilon shifts the player +1ms forward to safely land inside preroll.
			startOffset = -(dist + leadIn - startEpsilon)
		}
	}

	// Second pass: emit lines, rewrite segment URIs, splice after target,
	// and shift every upstream PDT that appears AFTER the splice point by
	// +prerollDur (the splice extends the local timeline by that amount).
	//
	// We intentionally do NOT emit our own post-preroll PDT inside the splice
	// block. Instead we wait: if upstream provides an explicit PDT for the
	// next segment, we shift and emit it. If upstream provides no per-segment
	// PDTs after the splice, we lazily emit our own anchor right before the
	// next EXTINF or segment URI (whichever comes first).
	//
	// We also drop any existing #EXT-X-START tag from upstream and emit our
	// own right before the first segment, so the player starts at the window
	// beginning and is guaranteed to traverse the preroll.
	const pdtFmt = "2006-01-02T15:04:05.000Z07:00"
	var (
		out                strings.Builder
		segCount           int
		spliced            bool
		postSpliceAnchored bool
		postSplicePDT      time.Time
		startEmitted       bool
	)
	shift := time.Duration(prerollDur * float64(time.Second))

	emitLazyAnchor := func() {
		if spliced && !postSpliceAnchored && !postSplicePDT.IsZero() {
			out.WriteString("#EXT-X-PROGRAM-DATE-TIME:" + postSplicePDT.Format(pdtFmt) + "\n")
			postSpliceAnchored = true
		}
	}

	emitStartIfNeeded := func() {
		if !startEmitted && startOffset < 0 {
			fmt.Fprintf(&out, "#EXT-X-START:TIME-OFFSET=%.3f,PRECISE=YES\n", startOffset)
			startEmitted = true
		}
	}

	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}

		// Drop any existing EXT-X-START — we emit our own
		if strings.HasPrefix(trim, "#EXT-X-START:") {
			continue
		}

		// PDT line — shift after splice (and count as anchor), pass through before
		if strings.HasPrefix(trim, "#EXT-X-PROGRAM-DATE-TIME:") {
			if spliced {
				if pdt := parsePDT(trim); !pdt.IsZero() {
					out.WriteString("#EXT-X-PROGRAM-DATE-TIME:" + pdt.Add(shift).Format(pdtFmt) + "\n")
					postSpliceAnchored = true
					continue
				}
			}
			out.WriteString(line + "\n")
			continue
		}

		// EXTINF — lazy-anchor BEFORE it, so the resulting order is PDT → EXTINF → URI
		if strings.HasPrefix(trim, "#EXTINF:") {
			emitStartIfNeeded()
			emitLazyAnchor()
			out.WriteString(line + "\n")
			continue
		}

		// Any other tag — pass through
		if strings.HasPrefix(trim, "#") {
			out.WriteString(line + "\n")
			continue
		}

		// Segment URI line.
		emitStartIfNeeded()
		emitLazyAnchor()
		out.WriteString(resolveURI(base, trim) + "\n")

		if segCount == insertAfter {
			seg := segments[segCount]
			var segEnd time.Time
			if !seg.pdt.IsZero() {
				segEnd = seg.pdt.Add(time.Duration(seg.duration * float64(time.Second)))
			}
			out.WriteString("#EXT-X-DISCONTINUITY\n")
			if !segEnd.IsZero() {
				out.WriteString("#EXT-X-PROGRAM-DATE-TIME:" + segEnd.Format(pdtFmt) + "\n")
			}
			fmt.Fprintf(&out, "#EXTINF:%.3f,\n", prerollDur)
			out.WriteString(prerollURL + "\n")
			out.WriteString("#EXT-X-DISCONTINUITY\n")

			spliced = true
			if !segEnd.IsZero() {
				postSplicePDT = segEnd.Add(shift)
			}
			// If the next segment carries its own explicit PDT in upstream,
			// that PDT (shifted) will anchor the post-preroll position.
			// Pre-set postSpliceAnchored to suppress our lazy emit so we
			// don't end up with two adjacent PDT lines.
			if segCount+1 < len(segments) && segments[segCount+1].hasExplicitPDT {
				postSpliceAnchored = true
			}
		}
		segCount++
	}

	return out.String(), insertAfter >= 0, len(segments)
}

