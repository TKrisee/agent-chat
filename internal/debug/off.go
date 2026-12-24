//go:build !debug

// Package debug does nothing in this build. See on.go.
package debug

import (
	"io"
	"net/http"
)

const On = false

type Transcript struct{}

func Open(string) error                       { return nil }
func Took(string, ...any) func(*error)        { return func(*error) {} }
func Requests(next http.Handler) http.Handler { return next }
func NewTranscript(string, any) *Transcript   { return nil }
func (*Transcript) Sent([]byte)               {}
func (*Transcript) Tee(r io.Reader) io.Reader { return r }
func (*Transcript) Close(error)               {}
