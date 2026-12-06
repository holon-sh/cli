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
	"bytes"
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
	Target Target            `json:"target"`
	Name   string            `json:"name"`
	Tools  []json.RawMessage `json:"tools"`
}

type Finding struct {
	Rule    string `json:"rule"`
	Tool    string `json:"tool"`
	Message string `json:"message"`
	Spec    string `json:"spec"`
}

func Check(tools []json.RawMessage) ([]Finding, error) {
	var findings []Finding
	return findings, run("check", tools, &findings)
}

func Generate(request GenerateRequest) (map[string][]byte, error) {
	var generated map[string]string
	if err := run("generate", request, &generated); err != nil {
		return nil, err
	}
	files := make(map[string][]byte, len(generated))
	for path, text := range generated {
		files[path] = []byte(text)
	}
	return files, nil
}

func run(function string, argument, answer any) error {
	var request bytes.Buffer
	request.WriteString(`{"` + function + `":`)
	if err := jsonv2.MarshalWrite(&request, argument, json.DefaultOptionsV1(), jsonv2.FormatNilSliceAsNull(false)); err != nil {
		return err
	}
	request.WriteByte('}')
	outcome := C.flong_run((*C.char)(unsafe.Pointer(unsafe.SliceData(request.Bytes()))), C.size_t(request.Len()))
	defer C.flong_free(outcome)
	text := unsafe.Slice((*byte)(unsafe.Pointer(outcome.text)), outcome.length)
	switch {
	case outcome.status == C.FLONG_REFUSED:
		return errors.New(string(text))
	case outcome.status != C.FLONG_ANSWERED:
		return fmt.Errorf("flong: %s", text)
	case answer == nil:
		return nil
	default:
		return json.Unmarshal(text, answer)
	}
}
