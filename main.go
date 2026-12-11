// Command tuneshine-shazam listens on the default microphone, identifies what
// is playing with Shazam, and shows the cover art on a Tuneshine.
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gen2brain/malgo"
	"github.com/njyeung/reels/shazam"
)

const (
	sampleRate = 16000 // what Shazam expects
	clipLength = 12 * time.Second
)

func main() {
	log.SetFlags(log.Ltime)
	host := flag.String("host", "", "Tuneshine host or IP (default: derived from TUNESHINE_ID in .env)")
	pause := flag.Duration("pause", 10*time.Second, "pause between scans")
	expire := flag.Duration("expire", 5*time.Minute, "clear the art this long after the last match")
	silence := flag.Float64("silence", 0.002, "skip clips quieter than this RMS level (0-1)")
	once := flag.Bool("once", false, "scan once and exit")
	flag.Parse()

	if *host == "" {
		id := tuneshineID()
		if len(id) < 4 {
			log.Fatal("set TUNESHINE_ID in .env (or the environment), or pass -host")
		}
		*host = "tuneshine-" + strings.ToLower(id[len(id)-4:]) + ".local"
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	device := newTuneshine(*host)
	var last string

	for ctx.Err() == nil {
		log.Print("listening...")
		samples, err := record(ctx, clipLength)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			log.Fatalf("microphone: %v", err)
		}

		if level := rms(samples); level < *silence {
			log.Printf("quiet (level %.4f), skipping", level)
		} else if song, err := recognize(ctx, samples); err != nil {
			log.Print(err)
		} else if song == nil {
			log.Printf("no match (level %.4f)", level)
		} else {
			if song.Key != last {
				log.Printf("%s - %s", song.Artist, song.Title)
			}
			// Sent on every match, to push the expiry back.
			if song.CoverArt == "" {
				log.Print("no cover art for this track")
			} else if err := device.show(ctx, song, *expire); err != nil {
				log.Printf("tuneshine: %v", err)
			} else {
				last = song.Key
			}
		}

		if *once {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(*pause):
		}
	}
}

// tuneshineID reads TUNESHINE_ID from the environment, falling back to .env.
func tuneshineID() string {
	if id := os.Getenv("TUNESHINE_ID"); id != "" {
		return id
	}
	data, err := os.ReadFile(".env")
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(data)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "TUNESHINE_ID="); ok {
			return strings.Trim(v, `"'`)
		}
	}
	return ""
}

// record captures d of mono 16-bit audio from the default input device.
func record(ctx context.Context, d time.Duration) ([]int16, error) {
	audio, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = audio.Uninit()
		audio.Free()
	}()

	config := malgo.DefaultDeviceConfig(malgo.Capture)
	config.Capture.Format = malgo.FormatS16
	config.Capture.Channels = 1
	config.SampleRate = sampleRate

	want := int(d.Seconds() * sampleRate)
	samples := make([]int16, 0, want)
	full := make(chan struct{})

	device, err := malgo.InitDevice(audio.Context, config, malgo.DeviceCallbacks{
		Data: func(_, input []byte, _ uint32) {
			for i := 0; i+1 < len(input) && len(samples) < want; i += 2 {
				samples = append(samples, int16(binary.LittleEndian.Uint16(input[i:])))
				if len(samples) == want {
					close(full)
				}
			}
		},
	})
	if err != nil {
		return nil, err
	}
	defer device.Uninit() // stops the callback before samples is returned

	if err := device.Start(); err != nil {
		return nil, err
	}
	select {
	case <-full:
		return samples, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(d + 5*time.Second):
		return nil, fmt.Errorf("no audio from input device")
	}
}

func rms(samples []int16) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, s := range samples {
		v := float64(s) / math.MaxInt16
		sum += v * v
	}
	return math.Sqrt(sum / float64(len(samples)))
}

// recognize writes the clip to a temporary WAV file, since the shazam package
// only takes a file path.
func recognize(ctx context.Context, samples []int16) (*shazam.Song, error) {
	f, err := os.CreateTemp("", "tuneshine-*.wav")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	defer f.Close()

	if err := writeWAV(f, samples); err != nil {
		return nil, err
	}
	return shazam.Recognize(ctx, f.Name())
}

// writeWAV writes an extensible WAV. The plain PCM header leaves the channel
// layout unspecified, which makes the shazam package's resampler fail with
// "Input changed".
func writeWAV(w io.Writer, samples []int16) error {
	size := uint32(len(samples) * 2)
	header := []any{
		[]byte("RIFF"), 60 + size, []byte("WAVE"),
		[]byte("fmt "), uint32(40), uint16(0xFFFE), uint16(1), // extensible, 1 channel
		uint32(sampleRate), uint32(sampleRate * 2), uint16(2), uint16(16),
		uint16(22), uint16(16), uint32(0x4), // extension size, valid bits, front center
		[]byte("\x01\x00\x00\x00\x00\x00\x10\x00\x80\x00\x00\xaa\x00\x38\x9b\x71"), // PCM GUID
		[]byte("data"), size, samples,
	}
	for _, field := range header {
		if err := binary.Write(w, binary.LittleEndian, field); err != nil {
			return err
		}
	}
	return nil
}

type tuneshine struct {
	url    string
	client *http.Client
}

func newTuneshine(host string) tuneshine {
	// The device is IPv4 only in practice; trying IPv6 first on .local is slow.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp4", addr)
	}
	return tuneshine{
		url:    "http://" + host,
		client: &http.Client{Timeout: 10 * time.Second, Transport: transport},
	}
}

// show tells the device to download and display the song's cover art.
func (t tuneshine) show(ctx context.Context, song *shazam.Song, expire time.Duration) error {
	body, err := json.Marshal(map[string]any{
		// The device takes http: URLs; Shazam's image host serves both.
		"imageUrl":    strings.Replace(song.CoverArt, "https://", "http://", 1),
		"trackName":   song.Title,
		"artistName":  song.Artist,
		"itemId":      song.Key,
		"serviceName": "Shazam",
		"expiresIn":   int(expire.Seconds()),
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url+"/image", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := t.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("status %d: %s", resp.StatusCode, msg)
	}
	return nil
}
