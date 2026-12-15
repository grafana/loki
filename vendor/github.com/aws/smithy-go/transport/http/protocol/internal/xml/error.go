package xml

import (
	"bytes"
	"encoding/xml"
	"io"
	"strings"
)

type protocolError struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

// GetProtocolErrorInfo extracts Smithy error details from a query-protocol
// response.
//
// This version of GetProtocolErrorInfo also handles the extraction of the
// modeled error body from the protocol wrapper so the caller can operate on it
// directly.
func GetProtocolErrorInfo(payload []byte) (code, message string, errorBody []byte, err error) {
	code = "UnknownError"
	message = code

	errorBody, err = ExtractElement(payload, "Error")
	if err == io.EOF {
		err = nil
		return
	}
	if err != nil || len(errorBody) == 0 {
		return
	}

	var errinf protocolError
	if err = xml.Unmarshal(errorBody, &errinf); err != nil {
		return
	}

	err = nil
	if len(errinf.Code) > 0 {
		code = errinf.Code
	}
	if len(errinf.Message) > 0 {
		message = errinf.Message
	}
	return
}

// WithRequestID wraps err with the service request ID found in an XML error
// response payload, if there is one.
//
// Legacy (pre schema serde) clients for the XML-error protocols (restXml,
// awsQuery, ec2Query) used the <RequestId> element of the error body as the
// request ID of the error when the response had no request ID header. Request
// IDs are an AWS SDK concept that smithy-go has no place to record, so the
// protocols hand the value over on the error instead: the returned error
// reports it through ServiceRequestID(), the same method the SDK's error
// wrapper (aws/transport/http ResponseErrorWrapper) exposes, and the wrapper
// uses it when it has no request ID from a response header.
func WithRequestID(err error, payload []byte) error {
	id := requestID(payload)
	if id == "" {
		return err
	}

	return &requestIDError{err: err, id: id}
}

type requestIDError struct {
	err error
	id  string
}

func (e *requestIDError) Error() string { return e.err.Error() }

func (e *requestIDError) Unwrap() error { return e.err }

func (e *requestIDError) ServiceRequestID() string { return e.id }

// requestID returns the text of the <RequestId> child of the root element
// (<RequestID> for ec2Query), which is where the services put it.
func requestID(payload []byte) string {
	d := xml.NewDecoder(bytes.NewReader(payload))
	depth := 0
	for {
		tok, err := d.Token()
		if err != nil {
			return ""
		}

		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if depth != 2 || !strings.EqualFold(t.Name.Local, "RequestId") {
				continue
			}

			var id string
			if err := d.DecodeElement(&id, &t); err != nil {
				return ""
			}
			return strings.TrimSpace(id)
		case xml.EndElement:
			depth--
		}
	}
}
