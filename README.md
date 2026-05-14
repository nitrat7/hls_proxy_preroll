# hls-preroll-stitcher

Server-side ad insertion (SSAI) prototype for HLS live streams. Splices a static
preroll segment into the live variant playlist using a `#EXT-X-DISCONTINUITY`
sandwich, with the splice position anchored by a wallclock timestamp encoded
into the variant URL.

Single Go file, stdlib only, ~530 LOC. PoC quality — see [Limitations](#limitations).

The implementation mirrors the schema observed on `sportschau-radio.ard-mcdn.de`:
no session store, no JWT, no redirects, no cookies. **The URL is the session.**

## How it works

```
                     ┌────────────────────┐
                     │ Player (hls.js,    │
                     │  AVPlayer, VLC...) │
                     └─────────┬──────────┘
                               │
              ┌────────────────┴──────────────────┐
              │ 1. GET /master.m3u8               │
              │ 2. GET /v/<idx>_<wallclock>.m3u8  │
              │ 3. GET <segment URLs>             │
              └────────────────┬──────────────────┘
                               │
                ┌──────────────▼───────────────┐
                │      stitcher (this code)    │
                │                              │
                │  /master.m3u8                │
                │   → fetch upstream master    │
                │   → rewrite variant URIs to  │
                │     /v/<idx>_<now>.m3u8      │
                │                              │
                │  /v/<idx>_<token>.m3u8       │
                │   → fetch upstream variant   │
                │   → splice preroll at        │
                │     PDT = token − offset     │
                │   → emit EXT-X-START         │
                └──────────────┬───────────────┘
                               │
              ┌────────────────┴─────────────────┐
              │ upstream live origin (CDN)       │
              │ • master.m3u8                    │
              │ • variant playlists              │
              │ • TS/fMP4 segments               │
              └──────────────────────────────────┘
```

### The splice

The variant URL `/v/<idx>_<wallclock>.m3u8` encodes the moment the master was
generated. On every variant request, the stitcher computes
`anchor = wallclock − offset` (default offset: 12 s) and locates the segment
whose `EXT-X-PROGRAM-DATE-TIME` range contains that anchor. The preroll is
inserted directly after that segment, between two `EXT-X-DISCONTINUITY` tags:

```
seg_X.ts                          ← splice-anchor segment (last live before preroll)
#EXT-X-DISCONTINUITY
#EXT-X-PROGRAM-DATE-TIME:<seg_X end>
#EXTINF:<prerollDur>,
<preroll URL>                     ← preroll segment, served from VOD origin
#EXT-X-DISCONTINUITY
#EXT-X-PROGRAM-DATE-TIME:<seg_X end + prerollDur>
seg_X+1.ts                        ← live continues; all subsequent PDTs shifted +prerollDur
```

Every upstream `EXT-X-PROGRAM-DATE-TIME` after the splice is rewritten with
`+prerollDur` because the splice extends the local timeline by that amount.

### EXT-X-START: making the player actually reach the preroll

Without `#EXT-X-START`, an HLS player starts at the live edge, where the
preroll is already in the past — and gets skipped. The stitcher emits

```
#EXT-X-START:TIME-OFFSET=-<dist>,PRECISE=YES
```

so the player lands sample-accurately at the start of the preroll segment
(`PRECISE=YES` skips into the exact position, no rounding to segment
boundaries). With `-lead-in 0` (default), the player enters at the preroll's
beginning — true preroll behaviour. Setting `-lead-in 4` gives an ARD-style
mid-roll experience with 4 s of live before the preroll.

### Statelessness

Because the wallclock is in the URL itself, every variant request is
self-contained. The stitcher needs no Redis, no database, no JWT verification,
no cookie handling. Two stitcher instances behind a load balancer can serve the
same client interchangeably. The CDN can cache the variant manifest for ~1 s
without breaking personalisation, since the URL itself only matches clients
that fetched the master within the same wallclock second.

## Quick start (local)

```bash
go run main.go
```

Defaults: listens on `:8080`, fetches 1Live master from WDR, splices in the ARD
Sportschau preroll bumper.

Test with curl, ffplay, or VLC:

```bash
curl -s http://localhost:8080/master.m3u8
ffplay -loglevel info http://localhost:8080/master.m3u8
vlc http://localhost:8080/master.m3u8
```

Verbose logging:

```bash
go run main.go -v
```

`/debug` exposes the variant URL store.

## Flags

| Flag | Default | Meaning |
| --- | --- | --- |
| `-listen` | `:8080` | HTTP listen address |
| `-master` | 1Live URL | Upstream master playlist URL |
| `-preroll` | ARD bumper URL | Preroll segment URL (TS or fMP4) |
| `-preroll-dur` | `4.0` | Preroll duration in seconds |
| `-offset` | `12` | Anchor offset: anchor PDT = `URL token − offset` seconds |
| `-fallback` | `true` | If PDT-based anchor can't be located, insert in the middle of the segment list |
| `-lead-in` | `0` | Seconds of live to play BEFORE the preroll. `0` = true preroll, `4` = ARD-style mid-roll |
| `-v` | `false` | Verbose request logging |

## Deployment: EC2 (ARM64, Amazon Linux 2023)

### Build static binary locally

```bash
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
  go build -ldflags="-s -w" -o stitcher main.go
```

### Provision the instance

* Instance type: `t4g.small` (or `t4g.nano` for absolute minimum)
* AMI: Amazon Linux 2023 ARM64
* Security group: SSH (22) from your IP, HTTP (8080) from `0.0.0.0/0` or your VPN
* Public IP: yes

### Push and install

```bash
scp stitcher ec2-user@<public-ip>:/tmp/
scp stitcher.service ec2-user@<public-ip>:/tmp/

ssh ec2-user@<public-ip> <<'EOF'
  sudo useradd -r -s /sbin/nologin stitcher
  sudo mkdir -p /opt/stitcher
  sudo mv /tmp/stitcher /opt/stitcher/
  sudo chown -R stitcher:stitcher /opt/stitcher
  sudo chmod 755 /opt/stitcher/stitcher
  sudo mv /tmp/stitcher.service /etc/systemd/system/
  sudo systemctl daemon-reload
  sudo systemctl enable --now stitcher
  systemctl status stitcher
EOF
```

### Iteration loop

After a code change, one-liner from your dev machine:

```bash
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o stitcher main.go && \
  scp stitcher ec2-user@<ip>:/tmp/ && \
  ssh ec2-user@<ip> 'sudo mv /tmp/stitcher /opt/stitcher/ && sudo systemctl restart stitcher'
```

### Verifying it runs

```bash
# logs (live tail)
ssh ec2-user@<ip> 'journalctl -u stitcher -f'

# version banner appears on startup
ssh ec2-user@<ip> 'journalctl -u stitcher -n 20 --no-pager'

# from outside
curl -i http://<public-ip>:8080/master.m3u8
curl -sI http://<public-ip>:8080/master.m3u8 | grep X-Stitcher-Version
```

### Custom configuration

Edit `/etc/systemd/system/stitcher.service` and adjust the `ExecStart` flags,
then:

```bash
sudo systemctl daemon-reload
sudo systemctl restart stitcher
```

## Deployment: Docker (optional)

A minimal multi-stage `Dockerfile` is included. Image size is ~6 MB
(distroless static).

```bash
docker build -t stitcher .
docker run --rm -p 8080:8080 stitcher -v
```

For later migration to ECS Fargate, build with buildx for ARM64:

```bash
docker buildx build --platform linux/arm64 -t <ecr-uri>/stitcher:latest --push .
```

## HTTPS / browser-based playback

For `hls.js` testing in the browser, you'll hit a mixed-content block on
plain HTTP. Three options to add TLS:

1. **CloudFront in front of the EC2** — free ACM cert, ~15 min setup, also
   exercises the CDN-cache behaviour you'll need in production
2. **Caddy on the EC2** with automatic Let's Encrypt — needs a domain pointing
   to the instance:
   ```bash
   caddy reverse-proxy --from https://stitcher.example.de --to :8080
   ```
3. **cloudflared / ngrok** for quick-and-dirty demos

ffplay, VLC, mpv, and native iOS/Android players don't care — plain HTTP is
fine for them.

## Limitations

This is a PoC. It deliberately omits things you'd want in production:

* **No URL signing.** Anyone can construct a variant URL with an arbitrary
  token value. In production, add HMAC over `<idx>|<wallclock>` with a server
  secret and reject mismatches.
* **No master caching.** Every `/master.m3u8` request re-fetches upstream.
  Fine at PoC scale; in production cache it for 30–60 s with invalidation on
  rendition list changes.
* **No segment proxying.** Variant manifests reference upstream segment URLs
  directly. The player hits the origin CDN for segments, so that CDN must
  allow `Access-Control-Allow-Origin: *` for browser-based players.
* **No multi-bitrate awareness.** If your master has alternate audio/subtitle
  renditions (`EXT-X-MEDIA`), each variant playlist receives an independent
  splice with no cross-rendition synchronisation. Fine for audio-only streams,
  problematic for video with multiple ABR ladders.
* **Codec consistency required.** The preroll segment must be compatible with
  the live stream's codec parameters (same AAC profile, sample rate, channel
  layout). Otherwise some players (older Smart TVs, some Android receivers)
  fail at the decoder reset across the discontinuity. Verify with `ffprobe`
  on both before going live.
* **HLS spec deviation.** `TIME-OFFSET` can exceed `3 × TARGETDURATION`, which
  some older players clamp. Modern players (AVPlayer, ExoPlayer, hls.js,
  Shaka) accept it.
* **No metrics.** Add Prometheus instrumentation before scale-out.

## Files

| File | Purpose |
| --- | --- |
| `main.go` | The stitcher itself |
| `stitcher.service` | systemd unit for Linux deployment |
| `Dockerfile` | Multi-stage build, distroless runtime |
| `main_test.go`, `main2_test.go`, `main3_test.go` | Splice / PDT / offset tests |

## Background

This was prototyped to understand the SSAI mechanic used by ARD Sportschau-Radio
and to evaluate whether the same pattern fits WDR's MCDN delivery model. The
session-via-URL approach turned out to be a remarkably clean fit for live
streaming SSAI — no state, fully CDN-cacheable segments, only the variant
manifest is per-second-unique.

## License

MIT (suggested — adjust to your org's policy before publishing).
