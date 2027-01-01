# Homeflix

A Netflix-style page for the movies on your Mac. Pick one and it plays on a TV with Chromecast built in, with no HDMI cable.

    brew install ffmpeg
    go build -o bin/homeflix ./cmd/homeflix
    bin/homeflix

The page opens at http://localhost:8484. It lists videos over 100 MB from Downloads, Movies and Desktop, and you can add folders. The Mac has to stay awake and on the TV's network while a movie plays; Homeflix keeps it from idling to sleep, but closing the lid still stops the movie.

## How it plays

- A file the TV can play (8-bit H.264 or HEVC in MP4, stereo) is sent as it is.
- Anything else is converted while you watch, with the Mac's video hardware. To skip, use the page: each skip starts a new stream at that point, which takes a few seconds.
- **Prepare for TV** converts the whole movie first. The TV then gets a normal file, so its remote can move to any point.

Subtitles come from the movie file or from an `.srt`, `.vtt` or `.ass` file with the same name next to it. Picture subtitles (PGS, VobSub) are not supported.

## Shows

Episodes are grouped into one tile per show, with seasons, stills and what was watched. At the end of an episode the next one starts by itself, which can be switched off in the show's window. These names are understood, on the Mac and in Drive:

- `Show.S01E02.Title.1080p.mkv`, `Show S01E01-E02.mkv` for two episodes in one file, `Show 1x02.mkv`
- `Show/Season 1/02 - Title.mkv`, `Show/Specials/01 - Title.mkv`

Episodes show up from 15 MB, as cartoons are often small.

## Google Drive

Install Google Drive for desktop (`brew install --cask google-drive`) and sign in to it. Its folders are found by themselves, and their movies show up next to the ones on the Mac. macOS may ask whether Terminal can read files managed by Google Drive; allow it.

- macOS fetches a movie while it plays, so your internet has to keep up with it, and the Drive app may keep what was read on the disk.
- Subtitle files next to the movie are ready at once. Subtitles inside a movie are spread over the whole file, so the first time they are read in the background for a few minutes while the movie starts without them.

rclone is not used: the Google sign-in it shares between all its users is being retired.

## Smooth picture

`cmd/castwatch` measures how smoothly the TV plays, without touching the movie: it asks the player for its clock several times a second and compares that with real time. On the Philips TV, the same movie gave:

| Picture sent | Speed | Time lost |
|---|---|---|
| 4K HEVC, 16 Mbps | 98.4 to 98.9% | 496 to 821 ms in about 45 s, in freezes of up to 184 ms per 5 s |
| 1080p HEVC, 8 Mbps, first 45 s | 99.99% | 48 ms in 44 s |
| 1080p HEVC, 8 Mbps, later minutes | 99.5 to 99.6% | 279 to 316 ms in 57 s, in hiccups of up to 195 ms per 5 s |

The Mac is not what holds it back: it converts 1080p about 10 times faster than real time, with even frames and no gaps in the sound, and Wi-Fi was steady in the same minute. What is left happens on the TV and is not solved yet. Still to compare, on a free TV: a prepared file against a live stream, and H.264 against HEVC.

The TV's own DLNA player (ExoPlayer, outside the browser engine) is the most promising way out, but does not play yet. `cmd/dlnaplay` gave it the original MKV and an MP4 with the same 10-bit 4K picture. Both times it asked for the file from the start seven times within a second and stopped. Next: a small 8-bit H.264 file to tell a handshake problem from a format problem.

1080p is smoother but not perfect, so it is the default, and the player's picture menu has 4K for TVs that can take it. The clock shows freezes, not single dropped frames, and it does not show the slight unevenness of 24 fps film on a 60 Hz screen; the TV's own motion setting deals with that.

## Sound in sync

`go test ./media` converts a clip that flashes and beeps at the same moment and fails if they end up more than 15 ms apart. It measures the stream, not the TV: if a TV or soundbar adds its own delay, move the sound with the timing menu in the player.

## What one TV taught us

Tested on a Philips 55PUT8215 (Android TV) with `cmd/castprobe`, which reports what a TV accepts:

| Stream | Result |
|---|---|
| H.264 8-bit MP4, 1080p and 4K | plays |
| HEVC 8-bit MP4, 4K | plays, with small freezes |
| HEVC 10-bit, MP4 or MKV | fails |
| HLS, TS or fMP4 | loads one segment, then hangs |
| Fragmented MP4 with `empty_moov`, sent while converting | plays |
| Fragmented MP4 with `delay_moov` | never starts |

After one failed load its player refuses every later one until it is closed, so Homeflix opens a new player for each movie.

## Privacy

The page answers only on this computer. The TV fetches the movie from a second port under a random address, which serves only what is playing. Nothing is sent to the internet, apart from reading Google Drive when it is connected.

Settings are in `~/Library/Application Support/Homeflix`, with prepared movies in `prepared`. Pictures and subtitles are in `~/Library/Caches/Homeflix`.
