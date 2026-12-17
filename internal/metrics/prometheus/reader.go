package prometheus

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

const InputPrefix = "KUBECTL_ORM_METRICS_INPUT_"
const MaxReaderExpressions = 16

// Both endpoints of this protocol are shipped from the same Go module. Keep
// the request in bounded environment entries so even a long expression is
// independent of shell quoting and Kubernetes environment expansion.
type ReaderInput struct {
	Config
	Expressions []string
	At          time.Time
}

// EncodeReaderFailure produces a short Kubernetes termination message. Only
// protocol codes cross the Pod boundary, so an endpoint cannot inject log text.
func EncodeReaderFailure(err error) string {
	var status promHTTPStatus
	var count promSeriesCount
	switch {
	case errors.As(err, &status):
		return fmt.Sprintf("http:%d", status)
	case errors.As(err, &count):
		return fmt.Sprintf("series:%d", count)
	default:
		return "request-failed"
	}
}

func DecodeReaderFailure(message string) error {
	code, number, _ := strings.Cut(message, ":")
	n, err := strconv.Atoi(number)
	if err == nil {
		switch {
		case code == "http" && n >= 100 && n <= 599:
			return promHTTPStatus(n)
		case code == "series" && n > 1:
			return promSeriesCount(n)
		}
	}
	return errors.New("metric reader could not complete the configured request")
}

// RunReader executes the fixed instant-query protocol inside the Job.
func RunReader(ctx context.Context, getenv func(string) string, out io.Writer) error {
	var encoded strings.Builder
	for i := 0; ; i++ {
		part := getenv(fmt.Sprintf("%s%d", InputPrefix, i))
		if part == "" {
			break
		}
		if encoded.Len()+len(part) > 2<<20 {
			return errors.New("metric reader input is too large")
		}
		encoded.WriteString(part)
	}
	b, err := base64.StdEncoding.DecodeString(encoded.String())
	var input ReaderInput
	if err != nil || json.Unmarshal(b, &input) != nil || len(input.Expressions) == 0 || len(input.Expressions) > MaxReaderExpressions {
		return errors.New("invalid metric reader input")
	}
	if err := input.Config.ValidateLocal(""); err != nil {
		return err
	}
	values, err := Evaluate(ctx, input.Expressions, input.At, input.Fetch)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(values)
}
