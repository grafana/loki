package logs

import (
	"fmt"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
)

// MessageEncoding selects how a logs section encodes the values of its message
// column. The zero value is [MessageEncodingPlain].
type MessageEncoding int

const (
	// MessageEncodingPlain stores the messages as plain values compressed with
	// Zstd.
	MessageEncodingPlain MessageEncoding = iota

	// MessageEncodingFSST stores the messages with FSST encoding and no
	// compression. A reader decodes only the messages it reads, at the cost
	// of a lower compression ratio than Zstd.
	MessageEncodingFSST

	// MessageEncodingOnPair stores the messages with OnPair encoding and no
	// compression. Like FSST, a reader decodes only the messages it reads.
	MessageEncodingOnPair
)

// Names of the message encodings in configuration.
const (
	messageEncodingPlainName  = "plain"
	messageEncodingFSSTName   = "fsst"
	messageEncodingOnPairName = "onpair"
)

// ParseMessageEncoding returns the MessageEncoding with the given name. The
// names are "plain", "fsst" and "onpair".
func ParseMessageEncoding(name string) (MessageEncoding, error) {
	switch name {
	case messageEncodingPlainName:
		return MessageEncodingPlain, nil
	case messageEncodingFSSTName:
		return MessageEncodingFSST, nil
	case messageEncodingOnPairName:
		return MessageEncodingOnPair, nil
	default:
		return MessageEncodingPlain, fmt.Errorf("unknown message encoding %q, must be %q, %q or %q", name, messageEncodingPlainName, messageEncodingFSSTName, messageEncodingOnPairName)
	}
}

// String returns the configuration name of e.
func (e MessageEncoding) String() string {
	switch e {
	case MessageEncodingPlain:
		return messageEncodingPlainName
	case MessageEncodingFSST:
		return messageEncodingFSSTName
	case MessageEncodingOnPair:
		return messageEncodingOnPairName
	default:
		return fmt.Sprintf("MessageEncoding(%d)", int(e))
	}
}

// columnOptions returns the encoding and compression of message pages.
//
// FSST and OnPair pages skip compression, so a reader can decode a message
// without decompressing the whole page.
func (e MessageEncoding) columnOptions() (datasetmd.EncodingType, datasetmd.CompressionType) {
	switch e {
	case MessageEncodingFSST:
		return datasetmd.ENCODING_TYPE_FSST, datasetmd.COMPRESSION_TYPE_NONE
	case MessageEncodingOnPair:
		return datasetmd.ENCODING_TYPE_ONPAIR, datasetmd.COMPRESSION_TYPE_NONE
	default:
		return datasetmd.ENCODING_TYPE_PLAIN, datasetmd.COMPRESSION_TYPE_ZSTD
	}
}
