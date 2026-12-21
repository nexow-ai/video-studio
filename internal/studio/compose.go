package studio

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var (
	videoArgs = []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "19", "-pix_fmt", "yuv420p", "-r", itoa(fps), "-video_track_timescale", "15360"}
	// draftArgs are for intermediate files: quick, large and close to lossless.
	draftArgs = []string{"-c:v", "libx264", "-preset", "ultrafast", "-crf", "12", "-pix_fmt", "yuv420p", "-r", itoa(fps), "-video_track_timescale", "15360"}
	// coverFilter fits any video to the frame and holds its last image if it ends early.
	coverFilter = fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=increase:out_color_matrix=bt709:out_range=tv,crop=%d:%d,setsar=1,fps=%d,tpad=stop_mode=clone:stop=-1,", outW, outH, outW, outH, fps) + bt709
)

const bt709 = "setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=tv"

func secs(s float64) string { return fmt.Sprintf("%.3f", s) }

// take is one performed scene: when each beat started and where the pointer clicked.
type take struct {
	Video  string    `json:"-"`
	Starts []float64 `json:"starts"`
	Dur    float64   `json:"dur"`
	Clicks []click   `json:"clicks"`
}

type click struct{ T, End, X, Y float64 }

// narratedTake lays beats end to end for scenes that are generated, not recorded.
func narratedTake(vs []voice) take {
	t := take{Dur: 0.4}
	for _, v := range vs {
		t.Starts = append(t.Starts, t.Dur)
		t.Dur += v.Dur + 0.35
	}
	t.Dur = max(t.Dur+0.3, 4)
	return t
}

// mix places each beat's narration at the moment the beat really started.
func mix(ctx context.Context, t take, vs []voice, out string) error {
	args := []string{"-f", "lavfi", "-t", secs(t.Dur), "-i", "anullsrc=r=48000:cl=stereo"}
	graph, names, n := "", "[0:a]", 1
	for i, v := range vs {
		if v.Audio == "" {
			continue
		}
		args = append(args, "-i", v.Audio)
		graph += fmt.Sprintf("[%d:a]aresample=48000,aformat=channel_layouts=stereo,adelay=%d:all=1[a%d];", n, int(t.Starts[i]*1000), n)
		names += fmt.Sprintf("[a%d]", n)
		n++
	}
	graph += fmt.Sprintf("%samix=inputs=%d:normalize=0:duration=first[a]", names, n)
	return ffmpeg(ctx, append(args, "-filter_complex", graph, "-map", "[a]", "-t", secs(t.Dur), "-c:a", "pcm_s16le", out)...)
}

type frame struct{ t, z, x, y float64 }

const zoomLevel = 1.4

// zoomPath turns clicks into camera keyframes: move in just before a click, follow
// nearby clicks, and move out once the pointer has been quiet for a while.
func zoomPath(clicks []click) []frame {
	var k []frame
	add := func(t, z, x, y float64) {
		if n := len(k); n > 0 {
			t = max(t, k[n-1].t+0.05)
		}
		k = append(k, frame{t, z, x, y})
	}
	for i, c := range clicks {
		first := i == 0 || c.T-clicks[i-1].End > 3
		if first {
			add(max(c.T-0.8, 0), 1, c.X, c.Y)
		} else {
			add(c.T-0.7, zoomLevel, clicks[i-1].X, clicks[i-1].Y)
		}
		add(c.T-0.05, zoomLevel, c.X, c.Y)
		if i+1 == len(clicks) || clicks[i+1].T-c.End > 3 {
			// Move out soon: the result of a click often appears somewhere else.
			add(c.End+0.4, zoomLevel, c.X, c.Y)
			add(c.End+1.1, 1, c.X, c.Y)
		}
	}
	return k
}

// expr writes one keyframed value as an ffmpeg expression of time T. It is a flat
// sum because deeply nested conditions are rejected.
func expr(k []frame, val func(frame) float64) string {
	const T = "(on/30)"
	var b strings.Builder
	fmt.Fprintf(&b, "lt(%s,%.3f)*%.3f", T, k[0].t, val(k[0]))
	for i := 1; i < len(k); i++ {
		a, z := k[i-1], k[i]
		fmt.Fprintf(&b, "+gte(%s,%.3f)*lt(%s,%.3f)*", T, a.t, T, z.t)
		if va, vz := val(a), val(z); va == vz {
			fmt.Fprintf(&b, "%.3f", va)
		} else {
			p := fmt.Sprintf("((%s-%.3f)/%.3f)", T, a.t, z.t-a.t)
			fmt.Fprintf(&b, "(%.3f+(%.3f)*%s*%s*(3-2*%s))", va, vz-va, p, p, p)
		}
	}
	last := k[len(k)-1]
	fmt.Fprintf(&b, "+gte(%s,%.3f)*%.3f", T, last.t, val(last))
	return b.String()
}

func cameraFilter(clicks []click) string {
	tail := ",tpad=stop_mode=clone:stop=-1," + bt709
	if len(clicks) == 0 {
		return fmt.Sprintf("fps=%d,scale=%d:%d:flags=lanczos", fps, outW, outH) + tail
	}
	k := zoomPath(clicks)
	return fmt.Sprintf("fps=%d,zoompan=d=1:fps=%d:s=%dx%d:z='%s':x='clip((%s)-iw/zoom/2,0,iw-iw/zoom)':y='clip((%s)-ih/zoom/2,0,ih-ih/zoom)'",
		fps, fps, outW, outH,
		expr(k, func(f frame) float64 { return f.z }),
		expr(k, func(f frame) float64 { return f.x }),
		expr(k, func(f frame) float64 { return f.y })) + tail
}

// titleFilter fades a scene title in and out. Text goes through a file, so nothing
// in it can be read as filter syntax.
func titleFilter(file string, big bool) string {
	style := "fontsize=44:x=72:y=h-th-90:borderw=0:box=1:boxcolor=0x10141b@0.85:boxborderw=26"
	if big {
		style = "fontsize=92:x=(w-tw)/2:y=(h-th)/2:shadowcolor=black@0.6:shadowx=3:shadowy=3"
	}
	return fmt.Sprintf("drawtext=font='DejaVu Sans\\:style=Bold':textfile='%s':expansion=none:fontcolor=white:%s:alpha='clip((t-0.3)/0.4,0,1)*clip((4-t)/0.4,0,1)'", file, style)
}

// composeScene renders one finished 1080p scene. presenter may be empty.
func composeScene(ctx context.Context, sc Scene, t take, wav, presenter, out string) error {
	args := []string{"-i", t.Video, "-i", wav}
	graph := "[0:v]"
	if sc.recorded() {
		graph += cameraFilter(t.Clicks)
	} else {
		graph += coverFilter
	}
	if sc.Title != "" {
		title := out + ".title.txt"
		if err := os.WriteFile(title, []byte(sc.Title), 0o644); err != nil {
			return err
		}
		defer os.Remove(title)
		graph += "," + titleFilter(title, sc.Kind == "clip")
	}
	if presenter != "" {
		args = append(args, "-i", presenter)
		graph += "[bg];[2:v]crop=ih:ih,scale=380:380,pad=388:388:4:4:white,tpad=stop_mode=clone:stop=-1[face];[bg][face]overlay=W-w-48:H-h-48"
	}
	args = append(args, "-filter_complex", graph+"[v]", "-map", "[v]", "-map", "1:a")
	args = append(append(args, videoArgs...), "-c:a", "aac", "-b:a", "192k", "-ar", "48000", "-t", secs(t.Dur), "-movflags", "+faststart", "-f", "mp4", out)
	return ffmpeg(ctx, args...)
}

func concat(ctx context.Context, parts []string, out string, args ...string) error {
	var list strings.Builder
	for _, p := range parts {
		fmt.Fprintf(&list, "file '%s'\n", strings.ReplaceAll(p, "'", `'\''`))
	}
	file := out + ".list.txt"
	if err := os.WriteFile(file, []byte(list.String()), 0o644); err != nil {
		return err
	}
	defer os.Remove(file)
	return ffmpeg(ctx, append(append([]string{"-f", "concat", "-safe", "0", "-i", file}, args...), "-movflags", "+faststart", "-f", "mp4", out)...)
}

// join puts finished scenes together at broadcast-style loudness.
func join(ctx context.Context, parts []string, out string) error {
	tmp := filepath.Join(filepath.Dir(out), "."+filepath.Base(out)+".tmp")
	defer os.Remove(tmp)
	if err := concat(ctx, parts, tmp, "-c:v", "copy", "-af", "loudnorm=I=-16:TP=-1.5:LRA=11", "-c:a", "aac", "-b:a", "192k", "-ar", "48000"); err != nil {
		return err
	}
	return os.Rename(tmp, out)
}

type cue struct {
	from, to float64
	text     string
}

// cues splits one beat into readable captions, using the character timings.
func cues(v voice, offset float64) []cue {
	if v.Text == "" {
		return nil
	}
	if len(v.Chars) == 0 {
		return []cue{{offset, offset + v.Dur, v.Text}}
	}
	const maxChars = 74
	var out []cue
	cur := cue{from: -1}
	flush := func() {
		if cur.text = strings.TrimSpace(cur.text); cur.text != "" {
			out = append(out, cur)
		}
		cur = cue{from: -1}
	}
	for i := 0; i < len(v.Chars); {
		// Take a word with the spaces after it.
		j, word := i, ""
		for j < len(v.Chars) && strings.TrimSpace(v.Chars[j]) != "" {
			word += v.Chars[j]
			j++
		}
		if len([]rune(cur.text))+len([]rune(word)) > maxChars {
			flush()
		}
		if word != "" {
			if cur.from < 0 {
				cur.from = offset + v.Starts[i]
			}
			cur.text += word
			cur.to = offset + v.Ends[j-1]
		}
		for j < len(v.Chars) && strings.TrimSpace(v.Chars[j]) == "" {
			j++
		}
		cur.text += " "
		if strings.HasSuffix(word, ".") || strings.HasSuffix(word, "?") || strings.HasSuffix(word, "!") {
			flush()
		}
		i = j
	}
	flush()
	return out
}

func srt(cs []cue) string {
	stamp := func(s float64) string {
		ms := int(math.Round(s * 1000))
		return fmt.Sprintf("%02d:%02d:%02d,%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
	}
	var b strings.Builder
	for i, c := range cs {
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n", i+1, stamp(c.from), stamp(c.to), c.text)
	}
	return b.String()
}

// wordStarts lists when words begin, as places where long audio may be split.
func wordStarts(t take, vs []voice) []float64 {
	var out []float64
	for i, v := range vs {
		for j := 1; j < len(v.Chars); j++ {
			if strings.TrimSpace(v.Chars[j-1]) == "" && strings.TrimSpace(v.Chars[j]) != "" {
				out = append(out, t.Starts[i]+v.Starts[j])
			}
		}
	}
	slices.Sort(out)
	return out
}
