package common

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"

	ffmpeg "github.com/u2takey/ffmpeg-go"
)

var (
	ffmpegPathOnce sync.Once
	ffmpegPath     string
)

// ResolveFFmpegPath locates the ffmpeg executable used for audio preview
// extraction. The upstream code relied on ffmpeg being on PATH; acceptance
// and local runs often launch the server or go test with a minimal PATH, so
// we additionally honor an explicit override and conventional install
// locations. The result is cached per process.
func ResolveFFmpegPath() string {
	ffmpegPathOnce.Do(func() {
		if override := os.Getenv("HEXAGON_FFMPEG"); override != "" {
			if _, err := os.Stat(override); err == nil {
				ffmpegPath = override
				return
			}
		}

		if path, err := exec.LookPath("ffmpeg"); err == nil {
			ffmpegPath = path
			return
		}

		candidates := []string{}
		if home, err := os.UserHomeDir(); err == nil {
			if runtime.GOOS == "windows" {
				candidates = append(candidates, filepath.Join(home, ".local", "bin", "ffmpeg.exe"))
			} else {
				candidates = append(candidates, filepath.Join(home, ".local", "bin", "ffmpeg"))
			}
		}

		if runtime.GOOS == "windows" {
			candidates = append(candidates,
				`C:\ffmpeg\bin\ffmpeg.exe`,
				`C:\Program Files\ffmpeg\bin\ffmpeg.exe`,
			)
			if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
				candidates = append(candidates, filepath.Join(
					localAppData, "Microsoft", "WinGet", "Links", "ffmpeg.exe",
				))
			}
		} else {
			candidates = append(candidates, "/usr/bin/ffmpeg", "/usr/local/bin/ffmpeg")
		}

		for _, candidate := range candidates {
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				ffmpegPath = candidate
				return
			}
		}

		// Fall back to the bare name; exec will resolve it via PATH and the
		// resulting error is reported by the caller.
		ffmpegPath = "ffmpeg"
	})

	return ffmpegPath
}

// ExtractAudioSnippet extracts a snippet from the audio byte slice, compresses it, and saves it into an MP3 file
func ExtractAudioSnippet(audioData []byte, offset int, duration int, bitrate int, storage Storage) ([]byte, error) {
	beatmapAudio, err := storage.CreateTempFile()
	if err != nil {
		return nil, err
	}

	_, err = beatmapAudio.Write(audioData)
	if err != nil {
		return nil, err
	}

	inputArgs := ffmpeg.KwArgs{"ss": offset}
	outputArgs := ffmpeg.KwArgs{"t": duration, "ab": bitrate}
	ffmpeg.LogCompiledCommand = false

	err = ffmpeg.Input(beatmapAudio.Name(), inputArgs).
		Output(beatmapAudio.Name()+".mp3", outputArgs).
		SetFfmpegPath(ResolveFFmpegPath()).
		Run()

	if err != nil {
		return nil, err
	}

	file, err := os.Open(beatmapAudio.Name() + ".mp3")
	if err != nil {
		return nil, err
	}

	defer func() {
		file.Close()
		os.Remove(beatmapAudio.Name())
		os.Remove(beatmapAudio.Name() + ".mp3")
	}()

	return io.ReadAll(file)
}
