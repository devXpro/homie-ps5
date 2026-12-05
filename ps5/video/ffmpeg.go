package video

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"strconv"
	"time"
)

// jpegQScale is ffmpeg's -q:v for the MJPEG encoder (2 best, 31 worst). With 5, 1280x720 test pictures that went
// through a 5 Mbps H.264 stream came out at 45-120 KB, very busy ones at up to about 190 KB.
const jpegQScale = 5

// scaleFilter fits the picture into 1280x720, keeping its aspect ratio; smaller pictures stay as they are.
const scaleFilter = "scale='min(1280,iw)':'min(720,ih)':force_original_aspect_ratio=decrease"

// decodeJPEG runs ffmpeg on an Annex-B stream that starts with a keyframe and returns the first picture as a JPEG.
// stdin gets the stream, stdout the JPEG; ctx bounds the run. ffmpeg still makes a picture when the decoder finds
// errors in the frame (it conceals them); its messages go to the debug log then.
//
// -flags2 +showall makes the decoder output a frame that is not an IDR: the keyframe may be a frame of I slices
// only, which older ffmpeg (5.x, as on a Raspberry Pi) holds back for want of an IDR or a recovery point.
func decodeJPEG(ctx context.Context, log *slog.Logger, ffmpeg string, c codec, stream []byte) ([]byte, error) {
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-flags2", "+showall",
		"-f", c.ffmpegFormat(), "-i", "pipe:0",
		"-frames:v", "1",
		"-vf", scaleFilter,
		"-q:v", strconv.Itoa(jpegQScale),
		"-f", "mjpeg", "pipe:1",
	}
	cmd := exec.CommandContext(ctx, ffmpeg, args...) //nolint:gosec // G204: ffmpeg from PATH, fixed arguments, no shell
	cmd.Stdin = bytes.NewReader(stream)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("video: ffmpeg could not decode the %s keyframe: %w: %s", c, err, tail(stderr.Bytes()))
	}
	out := stdout.Bytes()
	if len(out) < 2 || out[0] != 0xff || out[1] != 0xd8 {
		return nil, fmt.Errorf("video: ffmpeg returned no JPEG for the %s keyframe (%d bytes): %s", c, len(out),
			tail(stderr.Bytes()))
	}
	if stderr.Len() > 0 {
		log.Debug("video: ffmpeg reported errors in the keyframe", "stderr", tail(stderr.Bytes()))
	}
	return out, nil
}

// tail is the end of ffmpeg's error output, on one line.
func tail(b []byte) string {
	b = bytes.TrimSpace(b)
	if len(b) > 300 {
		b = b[len(b)-300:]
	}
	if len(b) == 0 {
		return "no message"
	}
	return string(bytes.ReplaceAll(b, []byte("\n"), []byte(" | ")))
}
