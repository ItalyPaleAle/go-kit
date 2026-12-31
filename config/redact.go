package config

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	yaml "sigs.k8s.io/yaml/goyaml.v3"
)

const omittedDetails = "details are omitted because they could include the contents of a referenced file"

var (
	// Matches the line number at the beginning of the errors from the YAML decoder
	errorLineRegexp = regexp.MustCompile(`^line (\d+): `)
	// Matches the error from the YAML decoder for values of the wrong type, which includes the beginning of the value
	wrongTypeRegexp = regexp.MustCompile("(?s)^(line \\d+: cannot unmarshal \\S+) `.*` (into [^`]+)$")
)

// redactDecodeError returns an error to use in place of err, which was returned while decoding the document, that doesn't include the contents of the referenced files
// Errors about values that are in the document itself are not changed
// The dstType argument is the type the document was decoded into, which must be a pointer
func (d *resolvedDocument) redactDecodeError(err error, dstType reflect.Type) error {
	// If the error is the same when the files have different contents, then it doesn't include them
	if d.placeholderError(dstType) == err.Error() {
		return err
	}

	// The decoder returns this error for values of the wrong type and for unknown fields, with a message for each one
	typeErr, ok := errors.AsType[*yaml.TypeError](err)
	if ok {
		msgs := make([]string, len(typeErr.Errors))
		for i, msg := range typeErr.Errors {
			msgs[i] = d.redactTypeErrorMessage(msg)
		}

		return &yaml.TypeError{Errors: msgs}
	}

	// All other errors come from custom decoders, such as UnmarshalText methods, and could include a value in any form
	lines := slices.Clone(d.refLines)
	slices.Sort(lines)
	lineStrs := make([]string, 0, len(lines))
	for _, line := range slices.Compact(lines) {
		lineStrs = append(lineStrs, strconv.Itoa(line))
	}

	return fmt.Errorf("invalid value, possibly from a file referenced on line %s: %s", strings.Join(lineStrs, ", "), omittedDetails)
}

func (d *resolvedDocument) redactTypeErrorMessage(msg string) string {
	match := errorLineRegexp.FindStringSubmatch(msg)
	if match == nil {
		return "invalid value: " + omittedDetails
	}

	// Referenced values don't change the line numbers, so messages for other lines are about values that are in the document
	line, err := strconv.Atoi(match[1])
	if err == nil && !slices.Contains(d.refLines, line) {
		return msg
	}

	// Remove the value but keep the type, which is needed to fix the error
	redacted := wrongTypeRegexp.ReplaceAllString(msg, "$1 $2")
	if redacted != msg {
		return redacted
	}

	return match[0] + "invalid value: " + omittedDetails
}

// placeholderError returns the error from decoding the document with a placeholder instead of the contents of the referenced files
// It returns an empty string if there's no error
func (d *resolvedDocument) placeholderError(dstType reflect.Type) (msg string) {
	// Custom decoders are not expected to panic, but this must not hide the original error
	defer func() {
		if recover() != nil {
			msg = ""
		}
	}()

	// Use a new value because the original one could already contain some of the referenced values
	err := decodeYAML(d.placeholder, reflect.New(dstType.Elem()).Interface())
	if err != nil {
		return err.Error()
	}
	return ""
}
