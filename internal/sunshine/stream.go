/*
Copyright 2025 Thibaut Lapierre.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package sunshine

import (
	"bufio"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// Stream is what Sunshine logs of a session's stream at info level.
// Numbers and a known encoder name alone: the log carries client
// addresses and names, and whoever views a desktop reads its status.
type Stream struct {
	// Encoder is one of encoders, or EncoderOther.
	Encoder string
	GPU     bool
	// Bitrate is in bits per second, 0 when not logged.
	Bitrate int64
	// Width and Height are the output Sunshine captures, 0 when not logged.
	Width, Height int32
	// FPS is the rate the client asked for, logged by the wlgrab capture
	// alone. 0 otherwise.
	FPS int32
}

// EncoderOther stands for a name not in encoders.
const EncoderOther = "other"

// encoders are the names Sunshine v2026.1128.53041 logs, src/video.cpp,
// each true when it encodes on a GPU.
var encoders = map[string]bool{"libx264": false, "libx265": false, "libsvtav1": false}

func init() {
	for _, codec := range []string{"h264", "hevc", "av1"} {
		for _, api := range []string{"nvenc", "vaapi", "vulkan", "qsv", "amf", "mf", "vt"} {
			encoders[codec+"_"+api] = true
		}
	}
}

// Each is a whole line of src/logging.cpp's format, at info.
const logPrefix = `^\[[0-9 :.-]+\]: Info: `

var (
	sessionStarted = regexp.MustCompile(logPrefix + `New streaming session started \[`)
	sessionEnded   = regexp.MustCompile(logPrefix + `CLIENT DISCONNECTED$`)
	encoderLine    = regexp.MustCompile(logPrefix + `Creating encoder \[([a-z0-9_]{1,32})\]$`)
	bitrateLine    = regexp.MustCompile(logPrefix + `Streaming bitrate is ([0-9]{1,10})$`)
	sizeLine       = regexp.MustCompile(logPrefix + `\[wayland\] Resolution: ([0-9]{1,5})x([0-9]{1,5})$`)
	fpsLine        = regexp.MustCompile(logPrefix + `\[wlgrab\] Requested frame rate \[([0-9]{1,4})fps\]$`)
)

// ParseStream reads the stream of the last session in a Sunshine log,
// nil when none runs: no session started, or the last one ended.
// Encoder, bitrate and fps come after its start: Sunshine logs both
// for its encoder probes too. The size is the last one logged: the
// probe at launch logs it before the session starts.
func ParseStream(log io.Reader) (*Stream, error) {
	var last *Stream
	var width, height int32
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 0, 4096), 1<<20)
	for lines.Scan() {
		line := strings.TrimSuffix(lines.Text(), "\r")
		if m := sizeLine.FindStringSubmatch(line); m != nil {
			width, height = bounded32(m[1], 8192), bounded32(m[2], 8192)
			continue
		}
		if sessionStarted.MatchString(line) {
			last = &Stream{}
			continue
		}
		if last == nil {
			continue
		}
		if sessionEnded.MatchString(line) {
			last = nil
		} else if m := encoderLine.FindStringSubmatch(line); m != nil {
			gpu, known := encoders[m[1]]
			last.Encoder, last.GPU = m[1], gpu
			if !known {
				last.Encoder = EncoderOther
			}
		} else if m := bitrateLine.FindStringSubmatch(line); m != nil {
			last.Bitrate = bounded(m[1], 1e9)
		} else if m := fpsLine.FindStringSubmatch(line); m != nil {
			last.FPS = bounded32(m[1], 1000)
		}
	}
	if err := lines.Err(); err != nil || last == nil {
		return nil, err
	}
	last.Width, last.Height = width, height
	return last, nil
}

// bounded is n when it is a whole number from 1 to most, else 0.
func bounded(n string, most int64) int64 {
	v, err := strconv.ParseInt(n, 10, 64)
	if err != nil || v < 1 || v > most {
		return 0
	}
	return v
}

func bounded32(n string, most int64) int32 {
	return int32(bounded(n, most))
}
