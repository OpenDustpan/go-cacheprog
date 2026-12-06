// Package protocol holds the messages of the GOCACHEPROG protocol that the go
// command and golangci-lint speak with a cache program over stdin and stdout.
package protocol

import "time"

// The commands that the go command sends.
const (
	CmdGet   = "get"
	CmdPut   = "put"
	CmdClose = "close"
)

// Request is one message from the go command. A put request with BodySize
// greater than zero is followed by a line with the body as a base64 JSON
// string.
type Request struct {
	ID       int64
	Command  string
	ActionID []byte `json:",omitempty"`
	OutputID []byte `json:",omitempty"`
	BodySize int64  `json:",omitempty"`
}

// Response is one message to the go command. The first response has ID 0 and
// lists the known commands.
type Response struct {
	ID            int64
	Err           string     `json:",omitempty"`
	KnownCommands []string   `json:",omitempty"`
	Miss          bool       `json:",omitempty"`
	OutputID      []byte     `json:",omitempty"`
	Size          int64      `json:",omitempty"`
	Time          *time.Time `json:",omitempty"`
	DiskPath      string     `json:",omitempty"`
}
