package scrape

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// FFprobeAvailable reports whether ffprobe is on PATH.
func FFprobeAvailable() bool {
	_, err := exec.LookPath("ffprobe")
	return err == nil
}

// FFmpegAvailable reports whether ffmpeg is on PATH.
func FFmpegAvailable() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// ProbeFile runs ffprobe with the legacy 60s timeout.
func ProbeFile(path string) (string, int64, error) {
	return ProbeFileTimeout(path, 60*time.Second)
}

// ProbeFileTimeout runs ffprobe on a media file (or STRM target URL)
// and returns the raw JSON plus the overall bitrate (bits/sec, 0 when
// unknown). ISO images cannot be probed this way and are reported as
// skipped so they are not retried forever.
func ProbeFileTimeout(path string, timeout time.Duration) (string, int64, error) {
	if strings.HasSuffix(strings.ToLower(path), ".iso") {
		return `{"skipped":"iso"}`, 0, nil
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "quiet", "-print_format", "json", "-show_format", "-show_streams", "-show_chapters", path)
	out, err := cmd.Output()
	if err != nil {
		return "", 0, fmt.Errorf("ffprobe %s: %w", path, err)
	}
	var v struct {
		Format struct {
			BitRate string `json:"bit_rate"`
		} `json:"format"`
	}
	_ = json.Unmarshal(out, &v)
	bitrate, _ := strconv.ParseInt(v.Format.BitRate, 10, 64)
	return string(out), bitrate, nil
}

// Screenshot grabs one frame at atSeconds into dest (JPEG) via ffmpeg.
func Screenshot(path string, atSeconds float64, dest string) error {
	return ScreenshotScaled(path, atSeconds, dest, 0)
}

// ScreenshotScaled is Screenshot with a max output width (0 = native;
// narrower sources are not upscaled).
func ScreenshotScaled(path string, atSeconds float64, dest string, maxWidth int) error {
	args := []string{"-y", "-v", "error",
		"-ss", strconv.FormatFloat(atSeconds, 'f', 1, 64),
		"-i", path, "-frames:v", "1"}
	if maxWidth > 0 {
		args = append(args, "-vf", fmt.Sprintf("scale='min(%d,iw)':-2", maxWidth))
	}
	args = append(args, "-q:v", "3", dest)
	cmd := exec.Command("ffmpeg", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg screenshot %s: %v: %s", path, err, string(out))
	}
	return nil
}
