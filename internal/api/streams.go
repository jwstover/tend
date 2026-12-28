package api

import "reflect"

// Stream describes one kind of stream: a numbered flow of bytes a method
// opens, with its own flow control (stream.credit).
type Stream struct {
	Name   string
	Access Access
	// OpenedBy is the method that opens it, "" until that method exists.
	OpenedBy string
	// Resume says where a new stream can pick up.
	Resume string
	// SlowReader says what happens when the client can't keep up.
	SlowReader string
	// Item is the type of each JSON line, nil when the bytes are not tend's
	// own format.
	Item reflect.Type
}

// Streams returns every kind of stream.
func Streams() []Stream {
	return []Stream{
		{
			Name: "step_log", Access: AccessOpen, OpenedBy: MethodRunLog,
			Resume: "byte offset", SlowReader: "waits",
		},
		{
			Name: "transcript", Access: AccessOpen, OpenedBy: MethodSessionTranscript,
			Resume: "byte offset", SlowReader: "waits", Item: reflect.TypeFor[TranscriptItem](),
		},
		{
			Name: "terminal", Access: AccessLocal,
			Resume: "snapshot", SlowReader: "skips output, then sends a snapshot",
		},
	}
}
