package customizations

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// HandleErrorResponseWithoutCode gives an error response that has no error
// code and message in its body, such as the response to a HEAD request, a
// body derived from the HTTP status code (404 is NotFound, "Not Found").
func HandleErrorResponseWithoutCode(stack *middleware.Stack) error {
	return stack.Deserialize.Insert(&errorCodeFromStatusMiddleware{}, "OperationDeserializer", middleware.After)
}

type errorCodeFromStatusMiddleware struct{}

func (*errorCodeFromStatusMiddleware) ID() string {
	return "S3:ErrorCodeFromStatus"
}

func (m *errorCodeFromStatusMiddleware) HandleDeserialize(
	ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler,
) (
	out middleware.DeserializeOutput, metadata middleware.Metadata, err error,
) {
	out, metadata, err = next.HandleDeserialize(ctx, in)
	if err != nil {
		return out, metadata, err
	}

	resp, ok := out.RawResponse.(*smithyhttp.Response)
	if !ok {
		return out, metadata, &smithy.DeserializationError{Err: fmt.Errorf("unknown transport type %T", out.RawResponse)}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return out, metadata, nil
	}

	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return out, metadata, &smithy.DeserializationError{Err: fmt.Errorf("read error response body: %w", err)}
	}

	resp.Body = io.NopCloser(bytes.NewReader(deriveErrorBody(resp.StatusCode, body)))
	return out, metadata, nil
}

// deriveErrorBody returns an error body with a code and message derived from
// the status code if the body has neither. Otherwise, or if the body can't be
// parsed, it is returned as is.
func deriveErrorBody(status int, body []byte) []byte {
	var parsed struct {
		Code      string `xml:"Code"`
		Message   string `xml:"Message"`
		RequestID string `xml:"RequestId"`
		HostID    string `xml:"HostId"`
	}
	if err := xml.NewDecoder(bytes.NewReader(body)).Decode(&parsed); err != nil && err != io.EOF {
		return body
	}
	if len(parsed.Code) != 0 || len(parsed.Message) != 0 {
		return body
	}

	text := http.StatusText(status)
	if text == "" {
		return body
	}

	var b bytes.Buffer
	b.WriteString("<Error>")
	writeElement(&b, "Code", strings.ReplaceAll(text, " ", ""))
	writeElement(&b, "Message", text)
	if len(parsed.RequestID) != 0 {
		writeElement(&b, "RequestId", parsed.RequestID)
	}
	if len(parsed.HostID) != 0 {
		writeElement(&b, "HostId", parsed.HostID)
	}
	b.WriteString("</Error>")
	return b.Bytes()
}

func writeElement(b *bytes.Buffer, name, value string) {
	b.WriteString("<" + name + ">")
	xml.EscapeText(b, []byte(value))
	b.WriteString("</" + name + ">")
}
