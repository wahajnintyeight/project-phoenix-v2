package google

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

type StreamSession struct {
	filePath string
	fileSize int64
	ctx      context.Context
	cancel   context.CancelFunc
	cmd      *exec.Cmd
	done     chan error
	mu       sync.RWMutex
}

// buildYtDlpCmd resolves yt-dlp binary and builds command
func buildYtDlpCmd(args ...string) (*exec.Cmd, error) {
	if cookieFile := strings.TrimSpace(os.Getenv("YT_DLP_COOKIES")); cookieFile != "" {
		if _, err := os.Stat(cookieFile); err == nil {
			args = append([]string{"--cookies", cookieFile}, args...)
		}
	}

	return buildYtDlpCmdWithoutCookies(args...)
}

// buildYtDlpCmdWithoutCookies is buildYtDlpCmd for anonymous requests. Some
// YouTube player clients are skipped by yt-dlp whenever login cookies are set.
func buildYtDlpCmdWithoutCookies(args ...string) (*exec.Cmd, error) {
	// Explicitly use Node for JavaScript runtime
	args = append([]string{"--js-runtime", "node:/usr/bin/node", "--remote-components", "ejs:github"}, args...)

	binstr := strings.TrimSpace(os.Getenv("YT_DLP_BIN"))
	if binstr != "" {
		parts := strings.Fields(binstr)
		if len(parts) > 0 {
			all := append(parts[1:], args...)
			if cmd, err := validateAndBuild(parts[0], all); err == nil {
				return cmd, nil
			}
		}
	}

	// TRY BINARY FIRST (before Python module)
	if path, err := exec.LookPath("yt-dlp"); err == nil {
		return exec.Command(path, args...), nil
	}

	// Fallback: compiled binary in common location
	if cmd, err := validateAndBuild("/usr/local/bin/yt-dlp", args); err == nil {
		return cmd, nil
	}

	// Last resort: Python module
	for _, py := range []string{"python3", "python"} {
		if path, err := exec.LookPath(py); err == nil {
			// Add back the -m yt_dlp for module execution
			moduleArgs := append([]string{"-m", "yt_dlp"}, args...)
			return exec.Command(path, moduleArgs...), nil
		}
	}

	return nil, fmt.Errorf("yt-dlp not found in PATH or as python module")
}

// runYtDlp executes yt-dlp command and captures output
func (yt *StreamSession) runYtDlp(cmd *exec.Cmd, progressCallback ProgressCallback, videoId string, videoTitle string, videoFormat string) {

	stderror, e := cmd.StderrPipe()
	if e != nil {
		yt.done <- fmt.Errorf("stderr pipe error: %w", e)
		close(yt.done)
		return
	}

	logger.Printf("Running: %s %s", cmd.Path, strings.Join(cmd.Args[1:], " "))

	// Send initial callback to indicate yt-dlp started
	if progressCallback != nil {
		progressCallback(10) // 10% indicates yt-dlp has started
	}

	if err := cmd.Start(); err != nil {
		logger.Printf("start yt-dlp: %v", err)
		yt.done <- err
		close(yt.done)
		return
	}
	var stderrBuf bytes.Buffer
	go func() {
		scanner := bufio.NewScanner(stderror)
		for scanner.Scan() {
			line := scanner.Text()
			stderrBuf.WriteString(line + "\n")
			logger.Printf("YT-DLP: %s", line)

			// Send progress callback on retry/format selection messages to keep client engaged
			if strings.Contains(line, "Retrying") || strings.Contains(line, "format") || strings.Contains(line, "extracting") {
				if progressCallback != nil {
					// Small progress update to show activity
					progressCallback(15) // 15% during format selection/retry
				}
			}

			// Extract progress percentage
			if matches := progressRegex.FindStringSubmatch(line); len(matches) > 1 {
				if percent, err := strconv.ParseFloat(matches[1], 64); err == nil {
					// Scale to 25-95% range (reserve 0-25 for queuing, 95-100 for finalization)
					scaledProgress := 25 + (percent * 0.7)
					if progressCallback != nil {
						progressCallback(scaledProgress)
					}
				}
			}
		}
	}()

	if err := yt.cmd.Wait(); err != nil {
		logger.Printf(" yt-dlp exited with error: %v", err)
		logger.Printf("STDERR: %s", stderrBuf.String())
		yt.done <- fmt.Errorf("yt-dlp failed: %w", err)
		close(yt.done)
		return
	}

	// Locate actual output file (handles cases like mp4.mp3 produced by post-processing)
	pattern := fmt.Sprintf("/tmp/yt-downloads/%s_%s*", videoTitle, videoId)
	logger.Printf(" Searching for files matching: %s", pattern)

	matches, gerr := filepath.Glob(pattern)
	if gerr != nil || len(matches) == 0 {
		logger.Printf(" No files found matching pattern")
		// List directory contents for debugging
		files, _ := os.ReadDir("/tmp/yt-downloads")
		logger.Printf(" Files in /tmp/yt-downloads:")
		for _, f := range files {
			if info, err := f.Info(); err == nil {
				logger.Printf("   - %s (size: %d)", f.Name(), info.Size())
			}
		}
		yt.done <- fmt.Errorf("file not found")
		close(yt.done)
		return
	}

	filePath := matches[0]
	logger.Printf(" Found file: %s", filePath)

	stat, err := os.Stat(filePath)
	if err != nil {
		yt.done <- fmt.Errorf("stat failed: %w", err)
		close(yt.done)
		return
	}

	yt.mu.Lock()
	yt.filePath = filePath
	yt.fileSize = stat.Size()
	yt.mu.Unlock()

	logger.Printf(" Download complete: %s (%d bytes)", filePath, stat.Size())
	yt.done <- nil
	close(yt.done)
}

// Wait blocks until the download finishes and returns error if any
func (yt *StreamSession) Wait() error {
	if yt == nil || yt.done == nil {
		return fmt.Errorf("invalid session")
	}
	err, ok := <-yt.done
	if !ok {
		return nil
	}
	return err
}

// GetFilePath returns the downloaded file path
func (yt *StreamSession) GetFilePath() string {
	yt.mu.RLock()
	defer yt.mu.RUnlock()
	return yt.filePath
}

// GetFileSize returns the downloaded file size
func (yt *StreamSession) GetFileSize() int64 {
	yt.mu.RLock()
	defer yt.mu.RUnlock()
	return yt.fileSize
}

func validateAndBuild(binPath string, args []string) (*exec.Cmd, error) {
	info, err := os.Stat(binPath)
	if err != nil {
		return nil, err
	}

	// Check if executable
	if info.Mode()&0111 == 0 {
		return nil, fmt.Errorf("binary not executable: %s", binPath)
	}

	return exec.Command(binPath, args...), nil
}

func DownloadYoutubeVideoToBuffer(videoLink string, videoId string, format string, quality string, bitRate string, videoTitle string, progressCallback ProgressCallback) (*StreamSession, error) {

	downloadDir := "/tmp/yt-downloads"
	if err := os.MkdirAll(downloadDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create download dir: %w", err)
	}

	// Prefer explicit videoLink when provided, otherwise construct from videoId
	videoURL := videoLink
	if videoURL == "" {
		videoURL = fmt.Sprintf("https://www.youtube.com/watch?v=%s", videoId)
	}

	logger.Printf("Downloading video %s in format %s, quality %s, bitrate %s", videoId, format, quality, bitRate)

	var args []string
	// Common args to reduce throttling and improve reliability
	commonArgs := []string{
		"--no-playlist",
		"--newline",
		"--no-mtime",
		"--downloader", "aria2c",
		"--downloader-args", "aria2c:-x 16 -k 1M",
		"--force-ipv4",
		"--concurrent-fragments", "5",
		"--user-agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
	}

	if format == "mp3" {
		args = append([]string{
			"--extract-audio",
			"--audio-format", "mp3",
			"--audio-quality", getBitrate(bitRate),
			"--output", fmt.Sprintf("/tmp/yt-downloads/%s_%s.%%(ext)s", videoTitle, videoId),
			videoURL,
		}, commonArgs...)
	} else {
		formatStr := buildVideoFormatString(format, quality)
		// Use progressive format for better stdout streaming
		args = append([]string{
			"--format", formatStr,
			"--output", fmt.Sprintf("/tmp/yt-downloads/%s_%s.%%(ext)s", videoTitle, videoId),
			videoURL,
		}, commonArgs...)
	}

	logger.Printf("YT-DLP POT URL: %s", os.Getenv("YT_DLP_POT_URL"))
	if potURL := os.Getenv("YT_DLP_POT_URL"); potURL != "" {
		args = append([]string{
			"--extractor-args", "youtubepot-bgutilhttp:base_url=" + potURL,
		}, args...)
	}

	cmd, err := buildYtDlpCmd(args...)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	session := &StreamSession{
		ctx:    ctx,
		cancel: cancel,
		cmd:    cmd,
		done:   make(chan error, 1),
	}

	go session.runYtDlp(cmd, progressCallback, videoId, videoTitle, format)

	return session, nil
}

// getBitrate returns valid bitrate for audio downloads
func getBitrate(bitrate string) string {
	validBitrates := map[string]string{
		"128k": "128K",
		"192k": "192K",
		"256k": "256K",
		"320k": "320K",
	}
	if b, exists := validBitrates[strings.ToLower(bitrate)]; exists {
		return b
	}
	return "192K"
}

// getStreamMimeType returns MIME type for streaming based on format
func GetStreamMimeType(format string) string {
	mimeTypes := map[string]string{
		"mp4":  "video/mp4",
		"webm": "video/webm",
		"mp3":  "audio/mpeg",
		"m4a":  "audio/mp4",
		"ogg":  "audio/ogg",
	}
	if mime, exists := mimeTypes[format]; exists {
		return mime
	}
	return "application/octet-stream"
}

func buildVideoFormatString(format, quality string) string {
	logger.Printf("🎬 buildVideoFormatString called: format=%s, quality=%s", format, quality)

	// Default to best if quality not specified
	if quality == "" || quality == "best" {
		quality = "best"
	}

	// Map quality strings to height constraints
	heightMap := map[string]string{
		"144p":  "144",
		"240p":  "240",
		"360p":  "360",
		"480p":  "480",
		"720p":  "720",
		"1080p": "1080",
		"1440p": "1440",
		"2160p": "2160",
	}

	height := heightMap[quality]
	if height == "" {
		// Try to extract height from quality string (e.g., "360" -> "360")
		if strings.Contains(quality, "p") {
			// Already in format like "360p", should have been in map
			logger.Printf("⚠️ Quality '%s' not recognized, falling back to best", quality)
			height = "best"
		} else if quality != "best" {
			// Might be just a number like "360"
			height = quality
		} else {
			height = "best"
		}
	}

	var formatStr string

	switch format {
	case "mp4":
		if height == "best" {
			formatStr = "best[ext=mp4]/best"
		} else {
			// Get best video+audio combo for specified height
			formatStr = fmt.Sprintf("best[height<=?%s][ext=mp4]+best[ext=m4a]/best[height<=?%s]/best[ext=mp4]+best", height, height)
		}

	case "webm":
		if height == "best" {
			formatStr = "best[ext=webm]/best"
		} else {
			formatStr = fmt.Sprintf("best[height<=?%s][ext=webm]/best[height<=?%s]/best[ext=webm]", height, height)
		}

	case "mkv":
		if height == "best" {
			formatStr = "best[ext=mkv]/best"
		} else {
			formatStr = fmt.Sprintf("best[height<=?%s][ext=mkv]/best[height<=?%s]/best[ext=mkv]", height, height)
		}

	default:
		// Default to mp4 best if format not recognized
		formatStr = "best[ext=mp4]/best"
	}

	logger.Printf("✅ Built format string: %s (height=%s)", formatStr, height)
	return formatStr
}

// audioAttempt is one way of asking yt-dlp for a video's audio.
type audioAttempt struct {
	name       string
	useCookies bool
	clients    string
	format     string
	// remux pipes the download through ffmpeg to drop any video track and
	// guarantee an MP4 container.
	remux bool
}

// audioAttempts are tried in order until one produces data.
var audioAttempts = []audioAttempt{
	{
		// visionos still returns plain audio-only URLs, but yt-dlp skips it when
		// login cookies are supplied, so this attempt must stay anonymous.
		name:    "anonymous",
		clients: "visionos,web_safari,mweb",
		format:  "bestaudio[ext=m4a]/bestaudio[acodec^=mp4a]",
	},
	{
		// The direct URLs above occasionally answer 403; the same client's HLS
		// audio is served separately.
		name:    "anonymous-hls",
		clients: "visionos",
		format:  "bestaudio[protocol^=m3u8][acodec!=?opus]",
		remux:   true,
	},
	{
		// For videos (or server IPs) where YouTube insists on a login. These
		// clients may only offer combined video+audio, hence the last selectors.
		name:       "cookies",
		useCookies: true,
		clients:    "default,web_safari,mweb",
		format:     "bestaudio[ext=m4a]/bestaudio[acodec^=mp4a]/bestaudio[acodec!=?opus]/worst[acodec^=mp4a][height>=360]/best[acodec^=mp4a]",
		remux:      true,
	},
}

// StreamYoutubeAudioDirect writes a video's audio to w as M4A without
// re-encoding, and returns the number of bytes written. It only falls back to
// another attempt while nothing has been written. Cancelling ctx stops it.
func StreamYoutubeAudioDirect(ctx context.Context, videoURL string, w io.Writer, progressCallback ProgressCallback) (int64, error) {
	if videoURL == "" {
		return 0, fmt.Errorf("videoURL is required")
	}

	var errs []error
	for _, attempt := range audioAttempts {
		written, err := streamAudioAttempt(ctx, attempt, videoURL, w, progressCallback)
		if err == nil && written == 0 {
			err = errors.New("no audio data received")
		}
		if err == nil {
			return written, nil
		}
		if ctx.Err() != nil {
			return written, ctx.Err()
		}
		err = fmt.Errorf("%s attempt: %w", attempt.name, err)
		if written > 0 {
			return written, err
		}
		logger.Printf("YT-DLP audio %v", err)
		errs = append(errs, err)
	}
	return 0, errors.Join(errs...)
}

func streamAudioAttempt(ctx context.Context, attempt audioAttempt, videoURL string, w io.Writer, progressCallback ProgressCallback) (int64, error) {
	// Cancelled on every return so no child process outlives the attempt.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	args := []string{
		"--format", attempt.format,
		"--no-playlist",
		"--newline",
		"--no-mtime",
		"--extractor-args", "youtube:player_client=" + attempt.clients,
		"--force-ipv4",
		"--socket-timeout", "30",
		"--user-agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
		"-o", "-",
		videoURL,
	}
	if potURL := os.Getenv("YT_DLP_POT_URL"); potURL != "" {
		args = append([]string{
			"--extractor-args", "youtubepot-bgutilhttp:base_url=" + potURL,
		}, args...)
	}

	build := buildYtDlpCmdWithoutCookies
	if attempt.useCookies {
		build = buildYtDlpCmd
	}
	ytdlp, err := build(args...)
	if err != nil {
		return 0, err
	}
	logger.Printf("YT-DLP CMD (audio, %s): %s %s", attempt.name, ytdlp.Path, strings.Join(ytdlp.Args[1:], " "))

	media, err := ytdlp.StdoutPipe()
	if err != nil {
		return 0, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := ytdlp.StderrPipe()
	if err != nil {
		return 0, fmt.Errorf("stderr pipe: %w", err)
	}
	if err := ytdlp.Start(); err != nil {
		return 0, fmt.Errorf("start yt-dlp: %w", err)
	}
	stopYtdlp := context.AfterFunc(ctx, func() { ytdlp.Process.Kill() })
	defer stopYtdlp()

	if progressCallback != nil {
		progressCallback(10)
	}

	lastError := make(chan string, 1)
	go func() { lastError <- monitorYtDlpAudio(stderr, progressCallback) }()

	var ffmpeg *exec.Cmd
	var ffmpegStderr bytes.Buffer
	source := media
	if attempt.remux {
		ffmpeg = exec.CommandContext(ctx, "ffmpeg",
			"-hide_banner", "-loglevel", "error",
			"-i", "pipe:0",
			"-map", "0:a:0", "-vn", "-c:a", "copy",
			// HLS audio is ADTS-framed, which MP4 rejects. AAC only, so the
			// remux formats must exclude other codecs.
			"-bsf:a", "aac_adtstoasc",
			"-movflags", "frag_keyframe+empty_moov+default_base_moof",
			"-frag_duration", "1000000",
			"-f", "mp4", "pipe:1",
		)
		ffmpeg.Stdin = media
		ffmpeg.Stderr = &ffmpegStderr
		if source, err = ffmpeg.StdoutPipe(); err == nil {
			err = ffmpeg.Start()
		}
		// ffmpeg holds its own handle; keeping ours open would leave yt-dlp
		// blocked on a full pipe if ffmpeg exits early.
		media.Close()
		if err != nil {
			cancel()
			<-lastError
			ytdlp.Wait()
			return 0, fmt.Errorf("start ffmpeg: %w", err)
		}
	}

	written, copyErr := io.Copy(w, source)
	if copyErr != nil {
		cancel()
	}

	var ffmpegErr error
	if ffmpeg != nil {
		ffmpegErr = ffmpeg.Wait()
	}
	reason := <-lastError
	ytdlpErr := ytdlp.Wait()

	switch {
	case copyErr != nil:
		return written, copyErr
	case ffmpegErr != nil && (ytdlpErr == nil || strings.Contains(reason, "Broken pipe")):
		// ffmpeg is the culprit; yt-dlp only failed because its reader went away.
		return written, fmt.Errorf("ffmpeg: %w: %s", ffmpegErr, strings.TrimSpace(ffmpegStderr.String()))
	case ytdlpErr != nil && reason != "":
		return written, fmt.Errorf("yt-dlp: %w: %s", ytdlpErr, reason)
	case ytdlpErr != nil:
		return written, fmt.Errorf("yt-dlp: %w", ytdlpErr)
	case ffmpegErr != nil:
		return written, fmt.Errorf("ffmpeg: %w: %s", ffmpegErr, strings.TrimSpace(ffmpegStderr.String()))
	}
	return written, nil
}

// monitorYtDlpAudio logs yt-dlp's stderr and reports progress until the stream
// ends, returning the last error line.
func monitorYtDlpAudio(stderr io.Reader, progressCallback ProgressCallback) string {
	var lastError string
	scanner := bufio.NewScanner(stderr)
	for scanner.Scan() {
		line := scanner.Text()
		if matches := progressRegex.FindStringSubmatch(line); len(matches) > 1 {
			if percent, err := strconv.ParseFloat(matches[1], 64); err == nil && progressCallback != nil {
				progressCallback(percent)
			}
			continue
		}
		if strings.HasPrefix(line, "ERROR") {
			lastError = line
		}
		logger.Printf("YT-DLP: %s", line)
	}
	return lastError
}

// StreamYoutubeVideoToStdout streams video directly to stdout without saving to disk
func StreamYoutubeVideoToStdout(videoLink string, videoId string, format string, quality string, progressCallback ProgressCallback) (*exec.Cmd, error) {
	// Prefer explicit videoLink when provided, otherwise construct from videoId
	videoURL := videoLink
	if videoURL == "" {
		videoURL = fmt.Sprintf("https://www.youtube.com/watch?v=%s", videoId)
	}

	logger.Printf("Streaming video %s in format %s, quality %s to stdout", videoId, format, quality)

	var args []string
	// Common args optimized for streaming
	commonArgs := []string{
		"-o", "-", // Output to stdout
		"--no-playlist",
		"--newline",
		"--no-mtime",
		"--force-ipv4",
		"--user-agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
	}

	if format == "mp3" {
		// For MP3, use bestaudio format with specified bitrate (requires ffmpeg for conversion)
		// If ffmpeg is not available, yt-dlp will fall back to downloading best audio stream
		bitrate := getBitrate(quality) // quality parameter used as bitrate for audio
		args = append([]string{
			"-f", "bestaudio",
			"--extract-audio",
			"--audio-format", "mp3",
			"--audio-quality", bitrate,
			videoURL,
		}, commonArgs...)
	} else {
		formatStr := buildVideoFormatString(format, quality)
		args = append([]string{
			"--format", formatStr,
			videoURL,
		}, commonArgs...)
	}

	cmd, err := buildYtDlpCmd(args...)
	if err != nil {
		return nil, err
	}

	// Setup stderr for progress monitoring
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("stderr pipe error: %w", err)
	}

	// Monitor stderr in background for progress updates
	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			line := scanner.Text()
			// logger.Printf("YT-DLP: %s", line)

			// Extract progress percentage
			if matches := progressRegex.FindStringSubmatch(line); len(matches) > 1 {
				if percent, err := strconv.ParseFloat(matches[1], 64); err == nil {
					scaledProgress := 25 + (percent * 0.7)
					if progressCallback != nil {
						progressCallback(scaledProgress)
					}
				}
			}
		}
	}()

	logger.Printf("Running streaming command: %s %s", cmd.Path, strings.Join(cmd.Args[1:], " "))

	return cmd, nil
}

// buildStreamFormatString creates format string optimized for streaming
