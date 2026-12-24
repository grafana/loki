package labelquery

import (
	"fmt"
	"time"

	"github.com/grafana/loki/v3/pkg/logcli/client"
	"github.com/grafana/loki/v3/pkg/loghttp"
)

// LabelQuery contains all necessary fields to execute label queries and print out the results.
type LabelQuery struct {
	LabelName string
	Query     string
	Quiet     bool
	Start     time.Time
	End       time.Time
}

type queryLabelClient interface {
	ListLabelNamesWithQuery(queryStr string, quiet bool, start, end time.Time) (*loghttp.LabelResponse, error)
	ListLabelValuesWithQuery(name, queryStr string, quiet bool, start, end time.Time) (*loghttp.LabelResponse, error)
}

// DoLabels prints out label results.
func (q *LabelQuery) DoLabels(c client.Client) error {
	values, err := q.ListLabels(c)
	if err != nil {
		return err
	}
	for _, value := range values {
		fmt.Println(value)
	}
	return nil
}

// ListLabels returns an array of label strings.
func (q *LabelQuery) ListLabels(c client.Client) ([]string, error) {
	var labelResponse *loghttp.LabelResponse
	var err error
	if q.Query != "" {
		qc, ok := c.(queryLabelClient)
		if !ok {
			return nil, fmt.Errorf("client %T does not support filtering labels with a query selector", c)
		}
		if len(q.LabelName) > 0 {
			labelResponse, err = qc.ListLabelValuesWithQuery(q.LabelName, q.Query, q.Quiet, q.Start, q.End)
		} else {
			labelResponse, err = qc.ListLabelNamesWithQuery(q.Query, q.Quiet, q.Start, q.End)
		}
	} else if len(q.LabelName) > 0 {
		labelResponse, err = c.ListLabelValues(q.LabelName, q.Quiet, q.Start, q.End)
	} else {
		labelResponse, err = c.ListLabelNames(q.Quiet, q.Start, q.End)
	}
	if err != nil {
		return nil, err
	}
	return labelResponse.Data, nil
}
