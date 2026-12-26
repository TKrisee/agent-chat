---
name: web-videos
description: "Apply when the customer links a video, such as on YouTube, or the work should follow one: how a worker downloads it and looks through it picture by picture. Its part needs the programs yt-dlp and ffmpeg."
---

# Watching a video from the web

You can't play a video, but you can download it and look at its pictures. A title and a preview picture don't show how something moves, so never judge a film by them.

1. Download it, in a folder of its own so that nothing of it lands in the project. `ID` is a short name you give the film:

```sh
mkdir -p "$TMPDIR/films/ID" && cd "$TMPDIR/films/ID"
yt-dlp --ignore-config --no-playlist --no-cache-dir -f 'bv*[height<=720]+ba/b[height<=720]/b' -o 'film.%(ext)s' 'ADDRESS'; ls
```

   Warnings don't matter when the file is there. Below it is `film.webm`; write the name that `ls` showed, such as `film.mp4`.
2. Look over the whole film, one picture for every five seconds, sixteen on a sheet. A new command has forgotten the folder, so say it each time:

```sh
cd "$TMPDIR/films/ID" && ffmpeg -v error -y -i film.webm -vf 'fps=1/5,scale=480:-2,tile=4x4' whole-%02d.jpg
```

3. Look closely at each moment that matters, here two seconds from 1:12, twelve pictures a second:

```sh
cd "$TMPDIR/films/ID" && ffmpeg -v error -y -ss 1:12 -t 2 -i film.webm -vf 'fps=12,scale=480:-2,tile=6x4' -frames:v 1 at-1m12.jpg
```

4. Open the sheets and write down what you saw, with the time in the film. Say which film you watched and which not.

The film is there to learn from. Nothing of it goes into the project or into what you make.

`yt-dlp` and `ffmpeg` are programs on this computer. When one is missing, report `blocked` and name it. When a film can't be downloaded, because it is private or asks for a sign-in, never use the customer's browser or accounts for it. Say so in the chat at once, with what the page answered, and ask them to drop the file into the chat. Go on with the work that doesn't need it.
