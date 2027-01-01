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

## Sound in sync

`go test ./media` converts a clip that flashes and beeps at the same moment and fails if they end up more than 15 ms apart. It measures the stream, not the TV: if a TV or soundbar adds its own delay, move the sound with the timing menu in the player.

## What one TV taught us

Tested on a Philips 55PUT8215 (Android TV) with `cmd/castprobe`, which reports what a TV accepts:

| Stream | Result |
|---|---|
| H.264 8-bit MP4, 1080p and 4K | plays |
| HEVC 8-bit MP4, 4K | plays |
| HEVC 10-bit, MP4 or MKV | fails |
| HLS, TS or fMP4 | loads one segment, then hangs |
| Fragmented MP4 with `empty_moov`, sent while converting | plays |
| Fragmented MP4 with `delay_moov` | never starts |

After one failed load its player refuses every later one until it is closed, so Homeflix opens a new player for each movie.

## Privacy

The page answers only on this computer. The TV fetches the movie from a second port under a random address, which serves only what is playing. Nothing is sent to the internet.

Settings are in `~/Library/Application Support/Homeflix`, with prepared movies in `prepared`. Pictures and subtitles are in `~/Library/Caches/Homeflix`.
