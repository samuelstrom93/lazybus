// Package export writes peeked Service Bus messages to JSON Lines (.jsonl)
// files for manual export and mandatory pre-delete backups, and removes old
// ones. Each line is a
// self-contained JSON object carrying the namespace, entity, sub-queue, export
// timestamp, and original broker message fields.
package export

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/samuelstrom93/lazybus/internal/bus"
)

// SchemaVersion is the JSONL record schema version written by this package.
const SchemaVersion = 1

// Body encoding values used in Message.BodyEncoding.
const (
	BodyEncodingUTF8   = "utf8"
	BodyEncodingBase64 = "base64"
)

const (
	timestampLayout = "20060102T150405Z"
	maxEntityLen    = 128
	maxCollisions   = 1000
)

// Request describes one export of peeked Service Bus messages to a JSONL file.
// Messages are always written as passed (original broker values, never Pending
// Edits).
type Request struct {
	Dir       string // destination directory (required; use DefaultDir for the default)
	Namespace bus.Namespace
	Entity    bus.Entity
	SubQueue  bus.SubQueue
	Messages  []bus.Message
	Now       time.Time // export timestamp; defaults to time.Now().UTC() when zero
}

// Result describes a completed export file.
type Result struct {
	Path  string // full path to the written .jsonl file
	Count int    // number of messages written
}

// Record is one line of an exported JSONL file.
type Record struct {
	SchemaVersion int       `json:"schemaVersion"`
	Namespace     Namespace `json:"namespace"`
	Entity        Entity    `json:"entity"`
	SubQueue      string    `json:"subQueue"`
	ExportedAt    time.Time `json:"exportedAt"`
	Message       Message   `json:"message"`
}

// Namespace identifies the Service Bus namespace a message was exported from.
type Namespace struct {
	FQDN string `json:"fqdn"`
	Name string `json:"name"`
}

// Entity identifies the queue or topic subscription a message was exported from.
type Entity struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// Property is one typed application property in an exported message.
type Property struct {
	Key   string `json:"key"`
	Type  string `json:"type"`
	Value any    `json:"value"`
}

// Message is the serialized form of a bus.Message.
type Message struct {
	SequenceNumber             int64      `json:"sequenceNumber"`
	EnqueuedTime               time.Time  `json:"enqueuedTime"`
	MessageID                  string     `json:"messageId"`
	CorrelationID              string     `json:"correlationId"`
	Subject                    string     `json:"subject"`
	ContentType                string     `json:"contentType"`
	SessionID                  string     `json:"sessionId"`
	PartitionKey               string     `json:"partitionKey"`
	To                         string     `json:"to"`
	ReplyTo                    string     `json:"replyTo"`
	ReplyToSessionID           string     `json:"replyToSessionId"`
	TimeToLive                 string     `json:"timeToLive"`
	DeliveryCount              uint32     `json:"deliveryCount"`
	DeadLetterReason           string     `json:"deadLetterReason"`
	DeadLetterErrorDescription string     `json:"deadLetterErrorDescription"`
	DeadLetterSource           string     `json:"deadLetterSource"`
	Unsupported                string     `json:"unsupported,omitempty"`
	Properties                 []Property `json:"properties"`
	Body                       string     `json:"body"`
	BodyEncoding               string     `json:"bodyEncoding"`
}

// DefaultDir is $XDG_STATE_HOME/lazybus/exports, or
// ~/.local/state/lazybus/exports when XDG_STATE_HOME is unset or not absolute.
func DefaultDir(getenv func(string) string) (string, error) {
	dir := getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(dir) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "lazybus", "exports"), nil
}

// Write writes req.Messages atomically to a new JSONL file inside req.Dir.
// Directories are created with mode 0700 and export files with mode 0600.
// Collisions within the same second receive numeric suffixes (-1, -2, ...).
func Write(req Request) (Result, error) {
	if req.Dir == "" {
		return Result{}, errors.New("export: destination directory is empty")
	}
	if len(req.Messages) == 0 {
		return Result{}, errors.New("export: no messages to export")
	}
	if req.Now.IsZero() {
		req.Now = time.Now()
	}
	req.Now = req.Now.UTC()
	if err := os.MkdirAll(req.Dir, 0o700); err != nil {
		return Result{}, fmt.Errorf("export: create directory: %w", err)
	}
	prefix := sanitizeEntity(req.Entity.Path)
	ts := req.Now.Format(timestampLayout)
	path, err := writeAtomic(req.Dir, prefix, ts, func(w io.Writer) error {
		return Encode(w, req)
	})
	if err != nil {
		return Result{}, err
	}
	return Result{Path: path, Count: len(req.Messages)}, nil
}

// Encode writes req.Messages as JSON Lines to w (one JSON object per line,
// each ending with a newline).
func Encode(w io.Writer, req Request) error {
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, msg := range req.Messages {
		rec := NewRecord(req.Namespace, req.Entity, req.SubQueue, now, msg)
		if err := enc.Encode(rec); err != nil {
			return err
		}
	}
	return nil
}

// NewRecord builds the self-contained JSONL record for one peeked message.
func NewRecord(ns bus.Namespace, entity bus.Entity, subQueue bus.SubQueue, exportedAt time.Time, msg bus.Message) Record {
	return Record{
		SchemaVersion: SchemaVersion,
		Namespace: Namespace{
			FQDN: ns.FQDN,
			Name: ns.Name,
		},
		Entity: Entity{
			Path: entity.Path,
			Kind: entity.Kind.String(),
		},
		SubQueue:   subQueue.String(),
		ExportedAt: exportedAt.UTC(),
		Message:    convertMessage(msg),
	}
}

func convertMessage(msg bus.Message) Message {
	body, enc := encodeBody(msg.Body)
	ttl := ""
	if msg.TimeToLive != 0 {
		ttl = msg.TimeToLive.String()
	}
	props := make([]Property, len(msg.Properties))
	for i, p := range msg.Properties {
		props[i] = Property{
			Key:   p.Key,
			Type:  p.Type.String(),
			Value: convertPropertyValue(p.Value),
		}
	}
	return Message{
		SequenceNumber:             msg.SequenceNumber,
		EnqueuedTime:               msg.EnqueuedTime.UTC(),
		MessageID:                  msg.MessageID,
		CorrelationID:              msg.CorrelationID,
		Subject:                    msg.Subject,
		ContentType:                msg.ContentType,
		SessionID:                  msg.SessionID,
		PartitionKey:               msg.PartitionKey,
		To:                         msg.To,
		ReplyTo:                    msg.ReplyTo,
		ReplyToSessionID:           msg.ReplyToSessionID,
		TimeToLive:                 ttl,
		DeliveryCount:              msg.DeliveryCount,
		DeadLetterReason:           msg.DeadLetterReason,
		DeadLetterErrorDescription: msg.DeadLetterErrorDescription,
		DeadLetterSource:           msg.DeadLetterSource,
		Unsupported:                msg.Unsupported,
		Properties:                 props,
		Body:                       body,
		BodyEncoding:               enc,
	}
}

func encodeBody(b []byte) (string, string) {
	if utf8.Valid(b) {
		return string(b), BodyEncodingUTF8
	}
	return base64.StdEncoding.EncodeToString(b), BodyEncodingBase64
}

func convertPropertyValue(v any) any {
	switch v := v.(type) {
	case nil:
		return nil
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Sprint(v)
		}
		return v
	default:
		return v
	}
}

func sanitizeEntity(path string) string {
	var b strings.Builder
	b.Grow(min(len(path), maxEntityLen))
	for _, r := range path {
		if isSafeFilenameRune(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := b.String()
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", "_")
	}
	s = strings.TrimLeft(s, "._-")
	if len(s) > maxEntityLen {
		s = s[:maxEntityLen]
	}
	if s == "" {
		return "entity"
	}
	return s
}

func isSafeFilenameRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '.' || r == '_' || r == '-'
}

func writeAtomic(dir, prefix, ts string, writeFn func(io.Writer) error) (string, error) {
	tmp, err := os.CreateTemp(dir, ".export-*.jsonl.tmp")
	if err != nil {
		return "", fmt.Errorf("export: create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := writeAndSync(tmp, writeFn); err != nil {
		return "", err
	}
	return linkUnique(dir, tmpPath, prefix, ts)
}

func writeAndSync(f *os.File, writeFn func(io.Writer) error) error {
	bw := bufio.NewWriter(f)
	if err := writeFn(bw); err != nil {
		_ = f.Close()
		return fmt.Errorf("export: write: %w", err)
	}
	if err := bw.Flush(); err != nil {
		_ = f.Close()
		return fmt.Errorf("export: flush: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("export: sync: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("export: close: %w", err)
	}
	return nil
}

func linkUnique(dir, tmpPath, prefix, ts string) (string, error) {
	for i := range maxCollisions {
		name := fmt.Sprintf("%s-%s.jsonl", prefix, ts)
		if i > 0 {
			name = fmt.Sprintf("%s-%s-%d.jsonl", prefix, ts, i)
		}
		dst := filepath.Join(dir, name)
		err := os.Link(tmpPath, dst)
		if err == nil {
			return dst, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("export: place file: %w", err)
		}
	}
	return "", fmt.Errorf("export: too many files for %s-%s", prefix, ts)
}
