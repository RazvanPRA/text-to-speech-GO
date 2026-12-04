// Package protocol is the v1 wire contract between the server and its
// clients (the ABook phone, the abook-voice client CLI). docs/protocol.md is
// the specification; the golden files in testdata/golden pin the encoding.
//
// Control messages are JSON text frames with a "type" field. Audio travels in
// binary ABK2 frames (frame.go).
package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// Version is the protocol version a hello must ask for.
const Version = 1

// Message types.
const (
	// Client to server.
	TypeHello       = "hello"
	TypeJobOpen     = "job.open"
	TypeJobChapter  = "job.chapter"
	TypeJobClose    = "job.close"
	TypeChapterAck  = "chapter.ack"
	TypeJobCancel   = "job.cancel"
	TypeJobPriority = "job.priority"

	// Server to client.
	TypeWelcome       = "welcome"
	TypeJobAccepted   = "job.accepted"
	TypeJobProgress   = "job.progress"
	TypeChapterBegin  = "chapter.begin"
	TypeSentenceError = "sentence.error"
	TypeChapterEnd    = "chapter.end"
	TypeJobDone       = "job.done"
	TypeError         = "error"
)

// Priorities, as names on the wire.
const (
	PriorityNow     = "now"
	PrioritySoon    = "soon"
	PriorityPrepare = "prepare"
)

// Chapter statuses in chapter.end.
const (
	ChapterReady  = "ready"
	ChapterFailed = "failed"
)

// Error codes in an error message. The first group closes the connection.
const (
	CodeUnauthorized        = "unauthorized"
	CodeHelloTimeout        = "hello_timeout"
	CodeBadHello            = "bad_hello"
	CodeUnsupportedProtocol = "unsupported_protocol"
	CodeUnsupportedFormat   = "unsupported_format"
	CodeReplaced            = "replaced"
	CodeBusy                = "busy"
	CodeRevoked             = "revoked" // the device was removed: pair again
	CodeInternal            = "internal"

	CodeUnknownModel = "unknown_model"
	CodeUnknownVoice = "unknown_voice"
	CodeTooManyJobs  = "too_many_jobs"
	CodeInvalidJob   = "invalid_job"
	CodeNotFound     = "not_found"
	CodeBadMessage   = "bad_message"
	// CodeRateLimited (declared with the pairing codes) is also a per-job
	// WebSocket error: too many jobs created in the last hour.
)

// Sentence error code added by the hub when stored audio cannot be read.
// Synthesis error codes (engine, timeout, unknown_voice, ...) come from the
// scheduler unchanged.
const CodeAudioMissing = "audio_missing"

// HTTP error codes of POST /v1/pair (besides bad_message and internal).
const (
	CodeInvalidCode = "invalid_code" // wrong, expired, used or burned pairing code
	CodeRateLimited = "rate_limited" // too many requests; see Retry-After
)

// PairRequest is the body of POST /v1/pair (HTTP, not a WebSocket message).
type PairRequest struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

// PairResponse answers a successful pairing. The token is shown only here.
type PairResponse struct {
	Token    string `json:"token"`
	DeviceID string `json:"deviceId"`
	Server   string `json:"server"`
	Protocol int    `json:"protocol"`
}

// Message is any control message.
type Message interface {
	MessageType() string
}

// Hello is the first message of every connection.
type Hello struct {
	Token    string   `json:"token"`
	DeviceID string   `json:"deviceId"`
	Client   string   `json:"client"`
	Protocol int      `json:"protocol"`
	Formats  []string `json:"formats"`
}

// Welcome answers a valid hello.
type Welcome struct {
	Server           string     `json:"server"`
	Protocol         int        `json:"protocol"`
	Format           string     `json:"format"`
	ChaptersInFlight int        `json:"chaptersInFlight"`
	Limits           Limits     `json:"limits"`
	Models           []Model    `json:"models"`
	Jobs             []JobState `json:"jobs"`
}

// Limits tells the client what the server accepts.
type Limits struct {
	MaxSentenceChars int `json:"maxSentenceChars"` // UTF-16 code units
	MaxJobSentences  int `json:"maxJobSentences"`
	MaxActiveJobs    int `json:"maxActiveJobs"`
	MaxMessageBytes  int `json:"maxMessageBytes"`
	MaxJobsPerHour   int `json:"maxJobsPerHour"` // jobs a device may create per hour, cancelled ones included
}

// Model is a voice model the server can run now.
type Model struct {
	ID     string  `json:"id"`
	Kind   string  `json:"kind"`
	App    string  `json:"app,omitempty"` // the ABook app's short name ("kokoro"), accepted by job.open
	Voices []Voice `json:"voices"`
}

// Voice is one speaker of a model.
type Voice struct {
	Key        string   `json:"key"`
	Name       string   `json:"name"`
	Languages  []string `json:"languages"`
	SampleRate int      `json:"sampleRate"`
}

// JobState summarizes one of the device's jobs in welcome.
type JobState struct {
	JobID               string `json:"jobId"`
	BookID              string `json:"bookId"`
	Model               string `json:"model"`
	App                 string `json:"app,omitempty"` // the model's app name, if it is loaded: with voice, the cache folder
	Voice               string `json:"voice"`
	Status              string `json:"status"`
	Done                int    `json:"done"`
	Total               int    `json:"total"`
	UndeliveredChapters []int  `json:"undeliveredChapters"`
}

// JobOpen starts submitting a job.
type JobOpen struct {
	JobID        string `json:"jobId"`
	BookID       string `json:"bookId"`
	Model        string `json:"model"`
	Voice        string `json:"voice"`
	Lang         string `json:"lang"`
	Priority     string `json:"priority"`
	ChapterCount int    `json:"chapterCount"`
}

// Sentence is one sentence of a chapter, exactly as the client segmented it.
type Sentence struct {
	Idx  int    `json:"idx"`
	Text string `json:"text"`
}

// JobChapter carries one whole chapter.
type JobChapter struct {
	JobID     string     `json:"jobId"`
	Chapter   int        `json:"chapter"`
	Sentences []Sentence `json:"sentences"`
}

// JobClose ends the submission; synthesis starts.
type JobClose struct {
	JobID string `json:"jobId"`
}

// ChapterAck confirms a chapter is stored; the server purges its text.
type ChapterAck struct {
	JobID   string `json:"jobId"`
	Chapter int    `json:"chapter"`
}

// JobCancel stops a job.
type JobCancel struct {
	JobID string `json:"jobId"`
}

// JobPriority moves one chapter forward.
type JobPriority struct {
	JobID    string `json:"jobId"`
	Chapter  int    `json:"chapter"`
	Priority string `json:"priority"`
}

// JobAccepted confirms a closed job.
type JobAccepted struct {
	JobID string `json:"jobId"`
	Total int    `json:"total"`
}

// JobProgress reports synthesis progress (throttled).
type JobProgress struct {
	JobID        string  `json:"jobId"`
	Chapter      int     `json:"chapter"`
	ChapterDone  int     `json:"chapterDone"`
	ChapterTotal int     `json:"chapterTotal"`
	Done         int     `json:"done"`
	Total        int     `json:"total"`
	RTF          float64 `json:"rtf"`
}

// ChapterBegin precedes the frames of one chapter.
type ChapterBegin struct {
	JobID     string `json:"jobId"`
	Chapter   int    `json:"chapter"`
	Sentences int    `json:"sentences"`
}

// SentenceError replaces the frame of a sentence that has no audio.
type SentenceError struct {
	JobID   string `json:"jobId"`
	Chapter int    `json:"chapter"`
	Idx     int    `json:"idx"`
	Code    string `json:"code"`
}

// ChapterEnd closes a chapter push.
type ChapterEnd struct {
	JobID   string `json:"jobId"`
	Chapter int    `json:"chapter"`
	Status  string `json:"status"`
	Frames  int    `json:"frames"`
	Failed  int    `json:"failed"`
}

// JobDone reports that synthesis of a job has finished.
type JobDone struct {
	JobID  string `json:"jobId"`
	Status string `json:"status"`
}

// Error reports a problem. Fatal codes are followed by a close.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
	JobID   string `json:"jobId,omitempty"`
}

// MessageType implementations.
func (Hello) MessageType() string         { return TypeHello }
func (Welcome) MessageType() string       { return TypeWelcome }
func (JobOpen) MessageType() string       { return TypeJobOpen }
func (JobChapter) MessageType() string    { return TypeJobChapter }
func (JobClose) MessageType() string      { return TypeJobClose }
func (ChapterAck) MessageType() string    { return TypeChapterAck }
func (JobCancel) MessageType() string     { return TypeJobCancel }
func (JobPriority) MessageType() string   { return TypeJobPriority }
func (JobAccepted) MessageType() string   { return TypeJobAccepted }
func (JobProgress) MessageType() string   { return TypeJobProgress }
func (ChapterBegin) MessageType() string  { return TypeChapterBegin }
func (SentenceError) MessageType() string { return TypeSentenceError }
func (ChapterEnd) MessageType() string    { return TypeChapterEnd }
func (JobDone) MessageType() string       { return TypeJobDone }
func (Error) MessageType() string         { return TypeError }

// Errors returned by Decode.
var (
	ErrBadJSON     = errors.New("protocol: malformed message")
	ErrUnknownType = errors.New("protocol: unknown message type")
)

// Encode marshals m with its "type" first.
func Encode(m Message) ([]byte, error) {
	body, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	typ, err := json.Marshal(m.MessageType())
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.Grow(len(typ) + len(body) + 10)
	b.WriteString(`{"type":`)
	b.Write(typ)
	if len(body) > 2 { // not "{}"
		b.WriteByte(',')
		b.Write(body[1:])
	} else {
		b.WriteByte('}')
	}
	return b.Bytes(), nil
}

// Decode parses a control message into its typed struct (a value, not a
// pointer). Unknown fields are ignored so newer clients stay compatible.
// Errors never quote the payload: it may contain book text.
func Decode(data []byte) (Message, error) {
	var env struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, ErrBadJSON
	}
	var (
		m   Message
		err error
	)
	switch env.Type {
	case TypeHello:
		m, err = decodeAs[Hello](data)
	case TypeWelcome:
		m, err = decodeAs[Welcome](data)
	case TypeJobOpen:
		m, err = decodeAs[JobOpen](data)
	case TypeJobChapter:
		m, err = decodeAs[JobChapter](data)
	case TypeJobClose:
		m, err = decodeAs[JobClose](data)
	case TypeChapterAck:
		m, err = decodeAs[ChapterAck](data)
	case TypeJobCancel:
		m, err = decodeAs[JobCancel](data)
	case TypeJobPriority:
		m, err = decodeAs[JobPriority](data)
	case TypeJobAccepted:
		m, err = decodeAs[JobAccepted](data)
	case TypeJobProgress:
		m, err = decodeAs[JobProgress](data)
	case TypeChapterBegin:
		m, err = decodeAs[ChapterBegin](data)
	case TypeSentenceError:
		m, err = decodeAs[SentenceError](data)
	case TypeChapterEnd:
		m, err = decodeAs[ChapterEnd](data)
	case TypeJobDone:
		m, err = decodeAs[JobDone](data)
	case TypeError:
		m, err = decodeAs[Error](data)
	default:
		return nil, fmt.Errorf("%w (%d bytes of type)", ErrUnknownType, len(env.Type))
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

func decodeAs[T Message](data []byte) (Message, error) {
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, ErrBadJSON
	}
	return v, nil
}
