package adb

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"adbox-mcp/internal/adb/internal/errors"
)

var (
	whitespaceRegex = regexp.MustCompile(`^\s*$`)
)

func containsWhitespace(str string) bool {
	return strings.ContainsAny(str, " \t\v")
}

func isBlank(str string) bool {
	return whitespaceRegex.MatchString(str)
}

// wrapClientError adds the operation and the target to an error and keeps its
// ErrCode.
//
// IT MUST NOT PANIC. Not every error that reaches here was built by this package:
// net.Dial, the SOCKS5 proxy library and the wire layer all return their own types,
// and a caller that trips over one of them needs the failure back as an error, not
// a dead process. The old version asserted *Err and panicked otherwise, so a
// refused connection while starting a mirror took down the whole MCP server --
// every tool, every device, and the web portal with it.
func wrapClientError(err error, client interface{}, operation string, args ...interface{}) error {
	if err == nil {
		return nil
	}

	code := errors.NetworkError
	if e, ok := err.(*errors.Err); ok {
		code = e.Code
	}

	clientType := reflect.TypeOf(client)

	return &errors.Err{
		Code:    code,
		Cause:   err,
		Message: fmt.Sprintf("error performing %s on %s", fmt.Sprintf(operation, args...), clientType),
		Details: client,
	}
}
