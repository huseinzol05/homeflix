# Homeflix

A Netflix-style page for the movies on your Mac. Pick one and it plays on a TV with Chromecast built in, with no HDMI cable.

![The Homeflix page with a made-up library](docs/homeflix.jpg)

- Movies, shows with seasons, continue watching, and the next episode by itself
- Plays what the TV cannot: 10-bit HEVC, MKV and surround sound are converted while you watch, on the Mac's video hardware
- Or watch in the browser, also on a phone or another computer at home
- Subtitles from the movie, from a file next to it, or found on the internet
- Downloads from magnet links and `.torrent` files, directly or through your Real-Debrid account
- Google Drive, through Google's own Mac app
- One Go program and one HTML page; no account, no tracking

You need a Mac, [Go](https://go.dev/dl/) and ffmpeg:

    brew install ffmpeg
    CGO_ENABLED=0 go install github.com/huseinzol05/homeflix/cmd/homeflix@latest
    homeflix

`go install` puts the program in `~/go/bin`. If your shell does not find it, run `~/go/bin/homeflix`.

The page opens at http://localhost:8484. It lists videos over 100 MB from Downloads, Movies and Desktop, and you can add folders. The Mac has to stay awake and on the TV's network while a movie plays; Homeflix keeps it from idling to sleep, but closing the lid still stops the movie.

To start it when you log in, and again after a crash, switch that on in the settings window (press the name of the TV at the top right). It keeps the options that it runs with. macOS then asks whether Homeflix itself may read your folders and find devices on your network; allow both.

## How it plays

- A file the TV can play (8-bit H.264 or HEVC in MP4, stereo) is sent as it is.
- Anything else is converted while you watch. To the TV it looks like a finished file, so you can skip with the TV's own remote as well as on the page. A skip takes about a second.
- Surround sound is mixed down to stereo and evened out, like the night mode of a TV: it is made for a cinema, where quiet and loud are much further apart than is pleasant at home. Voices and effects are evened out apart, so that effects do not sink when somebody speaks. The player has a setting for louder or quieter effects. Stereo is left as it is, and so is a file that a browser plays without conversion.
- When a movie has several sound tracks, choose one in its window or in the player. Homeflix remembers it for the movie, and the language for other movies. Any but the first track means converting while you watch.
- **Prepare for TV** converts the whole movie first, for a computer that is too slow to do it while you watch.

Subtitles come from the movie file or from an `.srt`, `.vtt` or `.ass` file with the same name next to it. Picture subtitles (PGS, VobSub) are not supported.

When a movie has none in your language, **Find** in its window looks for them at [OpenSubtitles](https://www.opensubtitles.org), through the public [Stremio](https://www.stremio.com) services, without an account. It prefers those made for the same release and the same frame rate, and turns down those that do not run to the end of the movie. If they do not fit after all, **Find another** takes the next ones. Homeflix can also look for missing ones by itself; that is off until you switch it on. What it finds is kept with its settings, not next to your movies.

Subtitles that are too early or too late can be moved, by up to 10 seconds, and made smaller or larger: under **More** in the player, or above the picture in the browser. Homeflix remembers the time for each subtitle.

On the page, the space bar pauses, and the left and right arrows skip 10 seconds. Quick presses add up to one skip.

## In the browser

**Watch here** plays a movie on the page itself, and the TV stays free for something else. Homeflix remembers the same place for both, so you can stop in one and go on in the other.

An MP4 with 8-bit H.264 is sent as it is, with surround sound mixed down by the browser. Anything else is converted while you watch, to H.264 at 1080p at most, for up to three browsers at once.

Only the Mac itself can open the page, unless you start Homeflix with:

    homeflix -host 0.0.0.0

It then prints the addresses for your other devices. **Set a PIN for them** in the settings window (press the name of the TV at the top right), on the Mac itself. Each device has to type it once; after some wrong ones everybody has to wait. Without a PIN, everybody on your network can watch your movies, control the TV and start or delete downloads. The connection is not encrypted, so do not use a PIN that protects something else. Choosing folders and connecting Real-Debrid stay with the Mac. Computers on the internet are refused, but do not use this on a network you share with strangers.

## Your TV

TVs on your network are found by themselves, and the only one is chosen for you. Homeflix remembers the TV by its own ID, so it finds it again when your router gives it another address. The Mac and the TV have to be on the same network: a second router or mesh system often makes one of its own.

- **On or off:** the page shows next to the name of the TV whether it is on.
- **Switching it on:** pressing play wakes a TV that is off, with Wake-on-LAN. This needs the Wi-Fi (MAC) address of the TV, which macOS does not let apps look up: type it once in the TV window at the top right. Waking over Wi-Fi also has to be allowed in the TV's settings.
- **Switching it off:** the power button at the top works with Android TVs and Google TVs. The first time, the TV shows a code to type on the page. The key this gives is kept on your Mac, readable only by you.

## Shows

Episodes are grouped into one tile per show, with seasons, stills and what was watched. At the end of an episode the next one starts by itself, which can be switched off in the show's window. These names are understood, on the Mac and in Drive:

- `Show.S01E02.Title.1080p.mkv`, `Show S01E01-E02.mkv` for two episodes in one file, `Show 1x02.mkv`
- `Show/Season 1/02 - Title.mkv`, `Show/Specials/01 - Title.mkv`

Episodes show up from 15 MB, as cartoons are often small.

## Downloads

Press **Downloads** and paste a magnet link, or drop a `.torrent` file anywhere on the page. Only videos and subtitles are saved, to your Downloads folder, and they show up in the library when they are complete. Sharing stops when a download is finished, and downloads slow down while the TV is playing.

With **Connect**, downloads go through your own [Real-Debrid](https://real-debrid.com) account instead: you type a code on their site, so Homeflix never sees your password. The sign-in is kept on your Mac, readable only by you. If Real-Debrid refuses a torrent, Homeflix tells you and does not switch to other people's computers unless you ask.

Download only what you have the right to.

## Google Drive

Install Google Drive for desktop (`brew install --cask google-drive`) and sign in to it. Its folders are found by themselves, and their movies show up next to the ones on the Mac. macOS may ask whether Terminal can read files managed by Google Drive; allow it.

- macOS fetches a movie while it plays, so your internet has to keep up with it, and the Drive app may keep what was read on the disk.
- Subtitle files next to the movie are ready at once. Subtitles inside a movie are spread over the whole file, so the first time they are read in the background for a few minutes while the movie starts without them.

## Smooth picture

`cmd/castwatch` measures how evenly the TV plays, without touching the movie: it asks the player for its clock four times a second and compares that with real time. On a Philips TV, the same movie gave:

| Converted while watching | Time lost | Clock noise | Slowest answer |
|---|---|---|---|
| 1080p, stream without a length | about 300 ms a minute | 18 to 22 ms | 680 to 850 ms |
| 1080p, stream with its length | 4 ms in 54 s | 2.5 ms | 143 ms |
| 4K, stream with its length | 6 ms in 30 s | 3.8 ms | 202 ms |

The cause was not the Wi-Fi, the bitrate or the codec. ffmpeg cannot know how long a stream will be while it is converting, so it leaves the length out, and the TV works it out again with every piece that arrives. Homeflix writes the length into the header on its way to the TV (`media/length.go`). That alone made the picture even, and movies start in about 5 seconds.

The clock shows freezes, not single dropped frames, and it does not show the slight unevenness of 24 fps film on a 60 Hz screen; the TV's own motion setting deals with that.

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

After one failed load its player refuses every later one until it is closed, so Homeflix then opens a new player.

Its DLNA player (ExoPlayer) did not play the two 10-bit files we tried. `dlna` and `cmd/dlnaplay` are there for whoever wants to go on.

## Privacy

The page answers only on this computer, unless you start it with `-host`. The TV fetches the movie from a second port under a random address, which serves only what is playing. Nothing is sent to the internet, apart from downloads you start, reading Google Drive when it is connected, and looking for subtitles, which sends the title, the year and the episode. A direct torrent download shows your internet address to the others who share it, as with any torrent program.

Settings are in `~/Library/Application Support/Homeflix`, with prepared movies in `prepared`. Pictures and subtitles are in `~/Library/Caches/Homeflix`.

## Development

    go vet -tags nosqlite ./...
    go test -race -tags nosqlite ./...

The tests need ffmpeg, but no TV and no internet. `nosqlite`, like `CGO_ENABLED=0` above, leaves out a database the torrent library can use, which takes minutes to compile.

## License

[MIT](LICENSE). Homeflix is not connected to Netflix, Google, Real-Debrid or any TV maker.
