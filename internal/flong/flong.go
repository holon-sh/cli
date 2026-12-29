// Package flong checks MCP tool lists and generates typed clients from them with the C library
// that scripts/flong downloads.
package flong

// #cgo LDFLAGS: -L${SRCDIR}/lib
// #cgo darwin,amd64 LDFLAGS: -lflong-x86_64-apple-darwin
// #cgo darwin,arm64 LDFLAGS: -lflong-aarch64-apple-darwin
// #cgo linux,amd64 LDFLAGS: -lflong-x86_64-unknown-linux-gnu
// #cgo linux,arm64 LDFLAGS: -lflong-aarch64-unknown-linux-gnu
// #include "flong.h"
import "C"

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"unsafe"
)

type Target string

const (
	TargetTypeScript Target = "typescript"
	TargetPython     Target = "python"
	TargetGo         Target = "go"
)

type GenerateRequest struct {
	Target     Target            `json:"target"`
	Name       string            `json:"name"`
	Tools      []json.RawMessage `json:"tools"`
	Reserved   []string          `json:"reserved,omitempty"`
	Structured bool              `json:"structured,omitempty"`
	FileModule string            `json:"fileModule,omitempty"`
}

type Finding struct {
	Rule    string `json:"rule,omitempty"`
	Tool    string `json:"tool,omitempty"`
	Message string `json:"message"`
}

func Check(tools []json.RawMessage) ([]Finding, error)      { return run[[]Finding]("check", tools) }
func Generate(r GenerateRequest) (map[string]string, error) { return run[map[string]string]("generate", r) }

func run[T any](function string, argument any) (answer T, err error) {
	request, err := jsonv2.Marshal(map[string]any{function: argument}, json.DefaultOptionsV1(), jsonv2.FormatNilSliceAsNull(false))
	if err != nil {
		return answer, err
	}
	outcome := C.flong_run((*C.char)(unsafe.Pointer(unsafe.SliceData(request))), C.size_t(len(request)))
	defer C.flong_free(outcome)
	text := unsafe.Slice((*byte)(unsafe.Pointer(outcome.text)), outcome.length)
	switch outcome.status {
	case C.FLONG_REFUSED:
		return answer, errors.New(string(text))
	case C.FLONG_ANSWERED:
		return answer, json.Unmarshal(text, &answer)
	default:
		return answer, fmt.Errorf("flong: %s", text)
	}
}
