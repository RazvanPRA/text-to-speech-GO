package protocol

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// samples has one message of every type. The texts are synthetic.
var samples = []Message{
	Hello{Token: "dG9rZW4", DeviceID: "pixel-7", Client: "abook-android/0.9", Protocol: 1, Formats: []string{"aac", "pcm16"}},
	Welcome{
		Server: "abook-voice/0.6.0", Protocol: 1, Format: "aac", ChaptersInFlight: 2,
		Limits: Limits{MaxSentenceChars: 400, MaxJobSentences: 30000, MaxActiveJobs: 4, MaxMessageBytes: 16 << 20, MaxJobsPerHour: 30},
		Models: []Model{{ID: "kokoro-v1_0-int8", Kind: "kokoro", App: "kokoro", Voices: []Voice{
			{Key: "af_heart", Name: "Kokoro · Heart", Languages: []string{"en-US"}, SampleRate: 24000},
		}}},
		Jobs: []JobState{{
			JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a", BookID: "1b4e28ba-2fa1-11d2-883f-0016d3cca427",
			Model: "kokoro-v1_0-int8", App: "kokoro", Voice: "af_heart", Status: "queued", Done: 120, Total: 300,
			UndeliveredChapters: []int{0, 1},
		}},
	},
	JobOpen{
		JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a", BookID: "1b4e28ba-2fa1-11d2-883f-0016d3cca427",
		Model: "kokoro", Voice: "af_heart", Lang: "en-US", Priority: "prepare", ChapterCount: 2,
	},
	JobChapter{JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a", Chapter: 0, Sentences: []Sentence{
		{Idx: 0, Text: "The first sentence."}, {Idx: 1, Text: "Ăsta e al doilea."},
	}},
	JobClose{JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a"},
	ChapterAck{JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a", Chapter: 0},
	JobCancel{JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a"},
	JobPriority{JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a", Chapter: 7, Priority: "now"},
	JobAccepted{JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a", Total: 300},
	JobProgress{JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a", Chapter: 1, ChapterDone: 12, ChapterTotal: 40, Done: 52, Total: 300, RTF: 0.25},
	ChapterBegin{JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a", Chapter: 0, Sentences: 2},
	SentenceError{JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a", Chapter: 0, Idx: 1, Code: "engine"},
	ChapterEnd{JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a", Chapter: 0, Status: "ready", Frames: 1, Failed: 1},
	JobDone{JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a", Status: "done"},
	Error{Code: "unknown_model", Message: "model xtts is not loaded", JobID: "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a"},
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name)
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path) //nolint:gosec // test fixture
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s changed:\n got %s\nwant %s\nIf intended, update docs/protocol.md and run with -update.", name, got, want)
	}
}

func TestGoldenMessages(t *testing.T) {
	seen := map[string]bool{}
	for _, m := range samples {
		typ := m.MessageType()
		seen[typ] = true
		t.Run(typ, func(t *testing.T) {
			b, err := Encode(m)
			if err != nil {
				t.Fatal(err)
			}
			golden(t, typ+".json", append(b, '\n'))
			back, err := Decode(b)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(back, m) {
				t.Errorf("round trip:\n got %#v\nwant %#v", back, m)
			}
		})
	}
	if len(seen) != 15 {
		t.Errorf("samples cover %d message types, want 15", len(seen))
	}
}

// The pairing bodies are HTTP JSON, pinned like the messages.
func TestGoldenPairBodies(t *testing.T) {
	for name, v := range map[string]any{
		"pair.request.json":  PairRequest{Code: "042137", Name: "Pixel 7"},
		"pair.response.json": PairResponse{Token: "q3V1u0bN6m2lYcQpXw8vR4sT7aZk9eJdHf5gLiOyU1M", DeviceID: "3f2c9a4e-7b1d-4c8e-9f60-1a2b3c4d5e6f", Server: "abook-voice/0.7.0", Protocol: 1},
	} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		golden(t, name, append(b, '\n'))
	}
}

func TestEncodeTypeComesFirst(t *testing.T) {
	b, err := Encode(JobClose{JobID: "j"})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"type":"job.close","jobId":"j"}` {
		t.Fatalf("got %s", b)
	}
}

func TestDecodeErrors(t *testing.T) {
	secret := "a sentence from a book"
	for _, in := range []string{
		`not json ` + secret,
		`{"type":"nope","text":"` + secret + `"}`,
		`{"type":"job.chapter","jobId":"j","chapter":"x","sentences":[{"idx":0,"text":"` + secret + `"}]}`,
	} {
		_, err := Decode([]byte(in))
		if err == nil {
			t.Fatalf("Decode(%q) succeeded", in)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "book") {
			t.Fatalf("error leaks the payload: %v", err)
		}
	}
	if _, err := Decode([]byte(`{"type":"zzz"}`)); !errors.Is(err, ErrUnknownType) {
		t.Fatalf("got %v, want ErrUnknownType", err)
	}
}

func TestDecodeIgnoresUnknownFields(t *testing.T) {
	m, err := Decode([]byte(`{"type":"chapter.ack","jobId":"j","chapter":3,"future":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if m != (ChapterAck{JobID: "j", Chapter: 3}) {
		t.Fatalf("got %#v", m)
	}
}

// Real job ids are UUIDs (36 bytes), so the golden frame carries one.
const frameJobID = "8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a"

func sampleFrame() Frame {
	return Frame{
		JobID: frameJobID, Chapter: 3, Idx: 17,
		TextSHA1:   store.TextSHA1("The first sentence."),
		DurationMs: 1234, Rate: 24000, Format: FormatAAC,
		Data: []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p'},
	}
}

func TestGoldenFrame(t *testing.T) {
	f := sampleFrame()
	b, err := EncodeFrame(f)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "abk2_aac.hex", []byte(hex.EncodeToString(b)+"\n"))
	back, err := DecodeFrame(b)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, f) {
		t.Fatalf("round trip:\n got %#v\nwant %#v", back, f)
	}
	// Spot-check the layout so a golden rewrite cannot hide an endianness flip.
	const n = len(frameJobID) // 36
	if string(b[:4]) != "ABK2" || int(b[4]) != n || string(b[5:5+n]) != frameJobID {
		t.Fatalf("header: % x", b[:5+n])
	}
	if c := b[5+n:]; c[0] != 3 || c[1] != 0 || c[4] != 17 {
		t.Fatalf("chapter/idx not little-endian: % x", c[:8])
	}
	if len(b) != 46+n+8 {
		t.Fatalf("len %d", len(b))
	}
}

func TestDecodeFrameErrors(t *testing.T) {
	good, err := EncodeFrame(sampleFrame())
	if err != nil {
		t.Fatal(err)
	}
	bad := func(mut func([]byte) []byte) []byte {
		return mut(append([]byte(nil), good...))
	}
	cases := []struct {
		name string
		in   []byte
		want error
	}{
		{"empty", nil, ErrFrameShort},
		{"magic", bad(func(b []byte) []byte { b[3] = '1'; return b }), ErrFrameMagic},
		{"zero job", bad(func(b []byte) []byte { b[4] = 0; return b }), ErrFrameJobID},
		{"truncated header", good[:20], ErrFrameShort},
		{"missing data", good[:len(good)-1], ErrFrameLength},
		{"extra data", append(append([]byte(nil), good...), 0), ErrFrameLength},
		{"format", bad(func(b []byte) []byte { b[5+len(frameJobID)+36] = 9; return b }), ErrFrameFormat},
	}
	for _, c := range cases {
		if _, err := DecodeFrame(c.in); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
		}
	}
}

func TestEncodeFrameErrors(t *testing.T) {
	f := sampleFrame()
	f.JobID = ""
	if _, err := EncodeFrame(f); !errors.Is(err, ErrFrameJobID) {
		t.Fatalf("empty jobId: %v", err)
	}
	f.JobID = strings.Repeat("x", 256)
	if _, err := EncodeFrame(f); !errors.Is(err, ErrFrameJobID) {
		t.Fatalf("long jobId: %v", err)
	}
	f = sampleFrame()
	f.Format = 0
	if _, err := EncodeFrame(f); !errors.Is(err, ErrFrameFormat) {
		t.Fatalf("format: %v", err)
	}
}

func TestTextLenCountsUTF16(t *testing.T) {
	cases := map[string]int{"": 0, "abc": 3, "ăîșț": 4, "😀": 2, "a😀b": 4}
	for s, want := range cases {
		if got := TextLen(s); got != want {
			t.Errorf("TextLen(%q) = %d, want %d", s, got, want)
		}
	}
}

func TestValidateChapter(t *testing.T) {
	ok := []Sentence{{0, "One."}, {1, "Two."}}
	if err := ValidateChapter(ok, 400); err != nil {
		t.Fatal(err)
	}
	if err := ValidateChapter(nil, 400); err != nil {
		t.Fatalf("empty chapter: %v", err)
	}
	secret := "secret book words"
	cases := map[string][]Sentence{
		"gap":     {{0, "a"}, {2, "b"}},
		"start":   {{1, "a"}},
		"empty":   {{0, ""}},
		"nul":     {{0, secret + "\x00"}},
		"utf8":    {{0, secret + "\xff"}},
		"long":    {{0, strings.Repeat("a", 401)}},
		"surrog.": {{0, strings.Repeat("😀", 201)}}, // 402 UTF-16 units, 201 runes
	}
	for name, in := range cases {
		err := ValidateChapter(in, 400)
		if !errors.Is(err, ErrInvalidChapter) {
			t.Errorf("%s: got %v", name, err)
			continue
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: error leaks text: %v", name, err)
		}
	}
}

func TestParsePriority(t *testing.T) {
	for in, want := range map[string]store.Priority{"now": store.PriorityNow, "soon": store.PrioritySoon, "prepare": store.PriorityPrepare, "": store.PriorityPrepare} {
		got, err := ParsePriority(in)
		if err != nil || got != want {
			t.Errorf("ParsePriority(%q) = %v, %v", in, got, err)
		}
		if in != "" && PriorityName(got) != in {
			t.Errorf("PriorityName(%v) = %q", got, PriorityName(got))
		}
	}
	if _, err := ParsePriority("urgent"); !errors.Is(err, store.ErrInvalidPriority) {
		t.Fatalf("got %v", err)
	}
}

func TestValidJobID(t *testing.T) {
	for id, want := range map[string]bool{
		"8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a":   true,
		"8C1F6A52-0D7E-4B8E-9A51-3C2B1E0F4D6A":   true,
		"8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6":    false,
		"8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a0":  false,
		"8c1f6a520d7e-4b8e-9a51-3c2b1e0f4d6a-":   false,
		"8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6g":   false,
		"{8c1f6a52-0d7e-4b8e-9a51-3c2b1e0f4d6a}": false,
		"job-1":                                  false,
		"":                                       false,
	} {
		if got := ValidJobID(id); got != want {
			t.Errorf("%q: %v", id, got)
		}
	}
}
