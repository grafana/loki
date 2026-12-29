package syntax

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	"github.com/grafana/loki/v3/pkg/logql/log"
)

func NewStringLabelFilter(s string) *string {
	return &s
}

var ParseTestCases = []struct {
	in  string
	exp Expr
	err error
}{
	{
		in: `{app="foo"} |= "bar" | json | drop latency, status_code="200"`,
		exp: newPipelineExpr(
			newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "app", "foo")}),
			MultiStageExpr{
				newLineFilterExpr(log.LineMatchEqual, "", "bar"),
				&LineParserExpr{Op: OpParserTypeJSON},
				newDropLabelsExpr([]log.NamedLabelMatcher{
					log.NewNamedLabelMatcher(nil, "latency"),
					log.NewNamedLabelMatcher(mustNewMatcher(labels.MatchEqual, "status_code", "200"), ""),
				}),
			},
		),
	},
	{
		in: `{app="foo"} |= "bar" | json | keep latency, status_code="200"`,
		exp: newPipelineExpr(
			newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "app", "foo")}),
			MultiStageExpr{
				newLineFilterExpr(log.LineMatchEqual, "", "bar"),
				&LineParserExpr{Op: OpParserTypeJSON},
				newKeepLabelsExpr([]log.NamedLabelMatcher{
					log.NewNamedLabelMatcher(nil, "latency"),
					log.NewNamedLabelMatcher(mustNewMatcher(labels.MatchEqual, "status_code", "200"), ""),
				}),
			},
		),
	},
	{
		in: `{ foo = "bar" } | decolorize`,
		exp: newPipelineExpr(
			newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}),
			MultiStageExpr{
				newDecolorizeExpr(),
			},
		),
	},
	{
		in: `{ foo = "bar" }|logfmt|length>5d`,
		exp: newPipelineExpr(
			newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}),
			MultiStageExpr{
				newLogfmtParserExpr(nil),
				newLabelFilterExpr(log.NewDurationLabelFilter(log.LabelFilterGreaterThan, "length", 5*24*time.Hour)),
			},
		),
	},
	{
		in: `max without (bar) (count_over_time({ foo = "bar" }[5h]))`,
		exp: mustNewVectorAggregationExpr(&RangeAggregationExpr{
			Left: &LogRangeExpr{
				Left:     &MatchersExpr{Mts: []*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}},
				Interval: 5 * time.Hour,
			},
			Operation: "count_over_time",
		}, "max", &Grouping{
			Without: true,
			Groups:  []string{"bar"},
		}, nil),
	},
	{
		in: `topk(10,count_over_time({ foo = "bar" }[5h])) without (bar)`,
		exp: mustNewVectorAggregationExpr(&RangeAggregationExpr{
			Left: &LogRangeExpr{
				Left:     &MatchersExpr{Mts: []*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}},
				Interval: 5 * time.Hour,
			},
			Operation: "count_over_time",
		}, "topk", &Grouping{
			Without: true,
			Groups:  []string{"bar"},
		}, NewStringLabelFilter("10")),
	},
	{
		in: `max( sum(count_over_time({ foo = "bar" }[5h])) without (foo,bar) ) by (foo)`,
		exp: mustNewVectorAggregationExpr(mustNewVectorAggregationExpr(&RangeAggregationExpr{
			Left: &LogRangeExpr{
				Left:     &MatchersExpr{Mts: []*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}},
				Interval: 5 * time.Hour,
			},
			Operation: "count_over_time",
		}, "sum", &Grouping{
			Groups:  []string{"foo", "bar"},
			Without: true,
		}, nil), "max", &Grouping{
			Groups:  []string{"foo"},
			Without: false,
		}, nil),
	},
	{
		in:  `unk({ foo = "bar" }[5m])`,
		err: logqlerr.NewParseError("syntax error: unexpected IDENTIFIER", 1, 1),
	},
	{
		in:  `absent_over_time({ foo = "bar" }[5h]) by (foo)`,
		err: logqlerr.NewParseError("grouping not allowed for absent_over_time aggregation", 0, 0),
	},
	{
		in: `approx_count_distinct(mac, {foo="bar"}[1h] offset 5m) by (version)`,
		exp: &LabelAggregationExpr{
			Operation: OpTypeApproxCountDistinct,
			Label:     "mac",
			Left: &LogRangeExpr{
				Left:     newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}),
				Interval: time.Hour,
				Offset:   5 * time.Minute,
			},
			Grouping: &Grouping{Groups: []string{"version"}},
		},
	},
	{
		in:  `rate({ foo = "bar" }[5minutes])`,
		err: logqlerr.NewParseError(`unknown unit "minutes" in duration "5minutes"`, 0, 21),
	},
	{
		in:  `label_replace(rate({ foo = "bar" }[5m]),"foo","$1","bar","^^^^x43\\q")`,
		err: logqlerr.NewParseError("invalid regex in label_replace: error parsing regexp: invalid escape sequence: `\\q`", 0, 0),
	},
	// line filter for ip-matcher
	{
		in: `{foo="bar"} |= ip("123.123.123.123")|= "baz"`,
		exp: newPipelineExpr(
			newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}),
			MultiStageExpr{
				newNestedLineFilterExpr(
					newLineFilterExpr(log.LineMatchEqual, OpFilterIP, "123.123.123.123"),
					newLineFilterExpr(log.LineMatchEqual, "", "baz"),
				),
			},
		),
	},
	// label filter for ip-matcher
	{
		in: `{ foo = "bar" }|logfmt|addr=ip("1.2.3.4")`,
		exp: newPipelineExpr(
			newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}),
			MultiStageExpr{newLogfmtParserExpr(nil), newLabelFilterExpr(log.NewIPLabelFilter("1.2.3.4", "addr", log.LabelFilterEqual))},
		),
	},
	{
		in: `{foo="bar"} |= "baz" |~ "blip" != "flip" !~ "flap"`,
		exp: newPipelineExpr(
			newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}),
			MultiStageExpr{
				newNestedLineFilterExpr(
					newNestedLineFilterExpr(
						newNestedLineFilterExpr(
							newLineFilterExpr(log.LineMatchEqual, "", "baz"),
							newLineFilterExpr(log.LineMatchRegexp, "", "blip"),
						),
						newLineFilterExpr(log.LineMatchNotEqual, "", "flip"),
					),
					newLineFilterExpr(log.LineMatchNotRegexp, "", "flap"),
				),
			},
		),
	},
	{
		in: `bytes_over_time(({foo="bar"} |= "baz" |~ "blip" != "flip" !~ "flap" | unpack)[5m])`,
		exp: newRangeAggregationExpr(
			&LogRangeExpr{
				Left: newPipelineExpr(
					newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}),
					MultiStageExpr{
						newNestedLineFilterExpr(
							newNestedLineFilterExpr(
								newNestedLineFilterExpr(
									newLineFilterExpr(log.LineMatchEqual, "", "baz"),
									newLineFilterExpr(log.LineMatchRegexp, "", "blip"),
								),
								newLineFilterExpr(log.LineMatchNotEqual, "", "flip"),
							),
							newLineFilterExpr(log.LineMatchNotRegexp, "", "flap"),
						),
						newLabelParserExpr(OpParserTypeUnpack, ""),
					},
				),
				Interval: 5 * time.Minute,
			}, OpRangeTypeBytes, nil, nil),
	},
	{
		in: `count_over_time({foo="bar"}[5m] |= "baz" |~ "blip" != "flip" !~ "flap")`,
		exp: newRangeAggregationExpr(
			&LogRangeExpr{
				Left: newPipelineExpr(
					newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}),
					MultiStageExpr{
						newNestedLineFilterExpr(
							newNestedLineFilterExpr(
								newNestedLineFilterExpr(
									newLineFilterExpr(log.LineMatchEqual, "", "baz"),
									newLineFilterExpr(log.LineMatchRegexp, "", "blip"),
								),
								newLineFilterExpr(log.LineMatchNotEqual, "", "flip"),
							),
							newLineFilterExpr(log.LineMatchNotRegexp, "", "flap"),
						),
					},
				),
				Interval: 5 * time.Minute,
			}, OpRangeTypeCount, nil, nil),
	},
	{
		in:  `{foo="bar}`,
		err: logqlerr.NewParseError("literal not terminated", 1, 6),
	},

	{
		// require left associativity
		in: `
			sum(count_over_time({foo="bar"}[5m])) by (foo) /
			sum(count_over_time({foo="bar"}[5m])) by (foo) /
			sum(count_over_time({foo="bar"}[5m])) by (foo)
			`,
		exp: mustNewBinOpExpr(
			OpTypeDiv,
			&BinOpOptions{
				VectorMatching: &VectorMatching{Card: CardOneToOne},
			},
			mustNewBinOpExpr(
				OpTypeDiv,
				&BinOpOptions{
					VectorMatching: &VectorMatching{Card: CardOneToOne},
				},
				mustNewVectorAggregationExpr(newRangeAggregationExpr(
					&LogRangeExpr{
						Left: &MatchersExpr{
							Mts: []*labels.Matcher{
								mustNewMatcher(labels.MatchEqual, "foo", "bar"),
							},
						},
						Interval: 5 * time.Minute,
					}, OpRangeTypeCount, nil, nil),
					"sum",
					&Grouping{
						Without: false,
						Groups:  []string{"foo"},
					},
					nil,
				),
				mustNewVectorAggregationExpr(newRangeAggregationExpr(
					&LogRangeExpr{
						Left: &MatchersExpr{
							Mts: []*labels.Matcher{
								mustNewMatcher(labels.MatchEqual, "foo", "bar"),
							},
						},
						Interval: 5 * time.Minute,
					}, OpRangeTypeCount, nil, nil),
					"sum",
					&Grouping{
						Without: false,
						Groups:  []string{"foo"},
					},
					nil,
				),
			),
			mustNewVectorAggregationExpr(newRangeAggregationExpr(
				&LogRangeExpr{
					Left: &MatchersExpr{
						Mts: []*labels.Matcher{
							mustNewMatcher(labels.MatchEqual, "foo", "bar"),
						},
					},
					Interval: 5 * time.Minute,
				}, OpRangeTypeCount, nil, nil),
				"sum",
				&Grouping{
					Without: false,
					Groups:  []string{"foo"},
				},
				nil,
			),
		),
	},
	{
		in: `
					sum(count_over_time({foo="bar"}[5m])) by (foo) ^
					sum(count_over_time({foo="bar"}[5m])) by (foo) /
					sum(count_over_time({foo="bar"}[5m])) by (foo)
					`,
		exp: mustNewBinOpExpr(
			OpTypeDiv,
			&BinOpOptions{
				VectorMatching: &VectorMatching{Card: CardOneToOne},
			},
			mustNewBinOpExpr(
				OpTypePow,
				&BinOpOptions{
					VectorMatching: &VectorMatching{Card: CardOneToOne},
				},
				mustNewVectorAggregationExpr(newRangeAggregationExpr(
					&LogRangeExpr{
						Left: &MatchersExpr{
							Mts: []*labels.Matcher{
								mustNewMatcher(labels.MatchEqual, "foo", "bar"),
							},
						},
						Interval: 5 * time.Minute,
					}, OpRangeTypeCount, nil, nil),
					"sum",
					&Grouping{
						Without: false,
						Groups:  []string{"foo"},
					},
					nil,
				),
				mustNewVectorAggregationExpr(newRangeAggregationExpr(
					&LogRangeExpr{
						Left: &MatchersExpr{
							Mts: []*labels.Matcher{
								mustNewMatcher(labels.MatchEqual, "foo", "bar"),
							},
						},
						Interval: 5 * time.Minute,
					}, OpRangeTypeCount, nil, nil),
					"sum",
					&Grouping{
						Without: false,
						Groups:  []string{"foo"},
					},
					nil,
				),
			),
			mustNewVectorAggregationExpr(newRangeAggregationExpr(
				&LogRangeExpr{
					Left: &MatchersExpr{
						Mts: []*labels.Matcher{
							mustNewMatcher(labels.MatchEqual, "foo", "bar"),
						},
					},
					Interval: 5 * time.Minute,
				}, OpRangeTypeCount, nil, nil),
				"sum",
				&Grouping{
					Without: false,
					Groups:  []string{"foo"},
				},
				nil,
			),
		),
	},
	{
		// operator precedence before left associativity
		in: `
					sum(count_over_time({foo="bar"}[5m])) by (foo) +
					sum(count_over_time({foo="bar"}[5m])) by (foo) /
					sum(count_over_time({foo="bar"}[5m])) by (foo)
					`,
		exp: mustNewBinOpExpr(
			OpTypeAdd,
			&BinOpOptions{
				VectorMatching: &VectorMatching{Card: CardOneToOne},
			},
			mustNewVectorAggregationExpr(newRangeAggregationExpr(
				&LogRangeExpr{
					Left: &MatchersExpr{
						Mts: []*labels.Matcher{
							mustNewMatcher(labels.MatchEqual, "foo", "bar"),
						},
					},
					Interval: 5 * time.Minute,
				}, OpRangeTypeCount, nil, nil),
				"sum",
				&Grouping{
					Without: false,
					Groups:  []string{"foo"},
				},
				nil,
			),
			mustNewBinOpExpr(
				OpTypeDiv,
				&BinOpOptions{
					VectorMatching: &VectorMatching{Card: CardOneToOne},
				},
				mustNewVectorAggregationExpr(newRangeAggregationExpr(
					&LogRangeExpr{
						Left: &MatchersExpr{
							Mts: []*labels.Matcher{
								mustNewMatcher(labels.MatchEqual, "foo", "bar"),
							},
						},
						Interval: 5 * time.Minute,
					}, OpRangeTypeCount, nil, nil),
					"sum",
					&Grouping{
						Without: false,
						Groups:  []string{"foo"},
					},
					nil,
				),
				mustNewVectorAggregationExpr(newRangeAggregationExpr(
					&LogRangeExpr{
						Left: &MatchersExpr{
							Mts: []*labels.Matcher{
								mustNewMatcher(labels.MatchEqual, "foo", "bar"),
							},
						},
						Interval: 5 * time.Minute,
					}, OpRangeTypeCount, nil, nil),
					"sum",
					&Grouping{
						Without: false,
						Groups:  []string{"foo"},
					},
					nil,
				),
			),
		),
	},
	{
		// reduces binop with two literalExprs
		in: `sum(count_over_time({foo="bar"}[5m])) by (foo) + 1 / 2`,
		exp: mustNewBinOpExpr(
			OpTypeAdd,
			&BinOpOptions{
				VectorMatching: &VectorMatching{Card: CardOneToOne},
			},
			mustNewVectorAggregationExpr(
				newRangeAggregationExpr(
					&LogRangeExpr{
						Left: &MatchersExpr{
							Mts: []*labels.Matcher{
								mustNewMatcher(labels.MatchEqual, "foo", "bar"),
							},
						},
						Interval: 5 * time.Minute,
					}, OpRangeTypeCount, nil, nil),
				"sum",
				&Grouping{
					Without: false,
					Groups:  []string{"foo"},
				},
				nil,
			),
			&LiteralExpr{Val: 0.5},
		),
	},
	{
		// test signs
		in: `1 + -2 / 1`,
		exp: mustNewBinOpExpr(
			OpTypeAdd,
			&BinOpOptions{
				VectorMatching: &VectorMatching{Card: CardOneToOne},
			},
			&LiteralExpr{Val: 1},
			mustNewBinOpExpr(OpTypeDiv, &BinOpOptions{
				VectorMatching: &VectorMatching{Card: CardOneToOne},
			}, &LiteralExpr{Val: -2}, &LiteralExpr{Val: 1}),
		),
	},
	{
		in: `{app="foo"} |= "bar" | json |  status_code < 500 or status_code > 200 and latency >= 250ms `,
		exp: &PipelineExpr{
			Left: newMatcherExpr([]*labels.Matcher{{Type: labels.MatchEqual, Name: "app", Value: "foo"}}),
			MultiStages: MultiStageExpr{
				newLineFilterExpr(log.LineMatchEqual, "", "bar"),
				newLabelParserExpr(OpParserTypeJSON, ""),
				&LabelFilterExpr{
					LabelFilterer: log.NewOrLabelFilter(
						log.NewNumericLabelFilter(log.LabelFilterLesserThan, "status_code", 500.0),
						log.NewAndLabelFilter(
							log.NewNumericLabelFilter(log.LabelFilterGreaterThan, "status_code", 200.0),
							log.NewDurationLabelFilter(log.LabelFilterGreaterThanOrEqual, "latency", 250*time.Millisecond),
						),
					),
				},
			},
		},
	},
	{
		in: `{app="foo"} |= "bar" | json | latency >= 250ms or ( status_code < 500 and status_code > 200)
				| foo="bar" buzz!="blip", blop=~"boop" or fuzz==5`,
		exp: &PipelineExpr{
			Left: newMatcherExpr([]*labels.Matcher{{Type: labels.MatchEqual, Name: "app", Value: "foo"}}),
			MultiStages: MultiStageExpr{
				newLineFilterExpr(log.LineMatchEqual, "", "bar"),
				newLabelParserExpr(OpParserTypeJSON, ""),
				&LabelFilterExpr{
					LabelFilterer: log.NewOrLabelFilter(
						log.NewDurationLabelFilter(log.LabelFilterGreaterThanOrEqual, "latency", 250*time.Millisecond),
						log.NewAndLabelFilter(
							log.NewNumericLabelFilter(log.LabelFilterLesserThan, "status_code", 500.0),
							log.NewNumericLabelFilter(log.LabelFilterGreaterThan, "status_code", 200.0),
						),
					),
				},
				&LabelFilterExpr{
					LabelFilterer: log.NewAndLabelFilter(
						log.NewStringLabelFilter(mustNewMatcher(labels.MatchEqual, "foo", "bar")),
						log.NewAndLabelFilter(
							log.NewStringLabelFilter(mustNewMatcher(labels.MatchNotEqual, "buzz", "blip")),
							log.NewOrLabelFilter(
								log.NewStringLabelFilter(mustNewMatcher(labels.MatchRegexp, "blop", "boop")),
								log.NewNumericLabelFilter(log.LabelFilterEqual, "fuzz", 5),
							),
						),
					),
				},
			},
		},
	},
	{
		in: `{app="foo"} |= "bar" | json | latency >= 250ms or ( status_code < 500 and status_code > 200)
			| line_format "blip{{ .foo }}blop {{.status_code}}" | label_format foo=bar,status_code="buzz{{.bar}}"`,
		exp: &PipelineExpr{
			Left: newMatcherExpr([]*labels.Matcher{{Type: labels.MatchEqual, Name: "app", Value: "foo"}}),
			MultiStages: MultiStageExpr{
				newLineFilterExpr(log.LineMatchEqual, "", "bar"),
				newLabelParserExpr(OpParserTypeJSON, ""),
				&LabelFilterExpr{
					LabelFilterer: log.NewOrLabelFilter(
						log.NewDurationLabelFilter(log.LabelFilterGreaterThanOrEqual, "latency", 250*time.Millisecond),
						log.NewAndLabelFilter(
							log.NewNumericLabelFilter(log.LabelFilterLesserThan, "status_code", 500.0),
							log.NewNumericLabelFilter(log.LabelFilterGreaterThan, "status_code", 200.0),
						),
					),
				},
				newLineFmtExpr("blip{{ .foo }}blop {{.status_code}}"),
				newLabelFmtExpr([]log.LabelFmt{
					log.NewRenameLabelFmt("foo", "bar"),
					log.NewTemplateLabelFmt("status_code", "buzz{{.bar}}"),
				}),
			},
		},
	},
	{
		in:  "{app=~\"\xa0\xa1\"}",
		exp: nil,
		err: logqlerr.NewParseError("invalid UTF-8 encoding", 1, 7),
	},
	{
		in:  `count_over_time({app="foo"} |= "foo" | json | unwrap foo [5m])`,
		exp: nil,
		err: logqlerr.NewParseError("invalid aggregation count_over_time with unwrap", 0, 0),
	},
	{
		in: `sum_over_time({namespace="tns"} |= "level=error" | json |foo>=5,bar<25ms| unwrap bytes(foo) [5m])`,
		exp: newRangeAggregationExpr(
			newLogRange(&PipelineExpr{
				Left: newMatcherExpr([]*labels.Matcher{{Type: labels.MatchEqual, Name: "namespace", Value: "tns"}}),
				MultiStages: MultiStageExpr{
					newLineFilterExpr(log.LineMatchEqual, "", "level=error"),
					newLabelParserExpr(OpParserTypeJSON, ""),
					&LabelFilterExpr{
						LabelFilterer: log.NewAndLabelFilter(
							log.NewNumericLabelFilter(log.LabelFilterGreaterThanOrEqual, "foo", 5),
							log.NewDurationLabelFilter(log.LabelFilterLesserThan, "bar", 25*time.Millisecond),
						),
					},
				},
			},
				5*time.Minute,
				newUnwrapExpr("foo", OpConvBytes),
				nil),
			OpRangeTypeSum, nil, nil,
		),
	},
	{
		in: `sum_over_time({namespace="tns"} |= "level=error" | json |foo>=5,bar<25ms| unwrap bytes(foo) [5m] offset 5m)`,
		exp: newRangeAggregationExpr(
			newLogRange(&PipelineExpr{
				Left: newMatcherExpr([]*labels.Matcher{{Type: labels.MatchEqual, Name: "namespace", Value: "tns"}}),
				MultiStages: MultiStageExpr{
					newLineFilterExpr(log.LineMatchEqual, "", "level=error"),
					newLabelParserExpr(OpParserTypeJSON, ""),
					&LabelFilterExpr{
						LabelFilterer: log.NewAndLabelFilter(
							log.NewNumericLabelFilter(log.LabelFilterGreaterThanOrEqual, "foo", 5),
							log.NewDurationLabelFilter(log.LabelFilterLesserThan, "bar", 25*time.Millisecond),
						),
					},
				},
			},
				5*time.Minute,
				newUnwrapExpr("foo", OpConvBytes),
				newOffsetExpr(5*time.Minute)),
			OpRangeTypeSum, nil, nil,
		),
	},
	{
		in: `max_over_time({app="foo"} | unwrap bar [5m]) without (foo,bar)`,
		exp: newRangeAggregationExpr(
			newLogRange(
				newMatcherExpr([]*labels.Matcher{{Type: labels.MatchEqual, Name: "app", Value: "foo"}}),
				5*time.Minute,
				newUnwrapExpr("bar", ""),
				nil),
			OpRangeTypeMax, &Grouping{Without: true, Groups: []string{"foo", "bar"}}, nil,
		),
	},
	{
		in: `max_over_time({app="foo"} | unwrap bar [5m] offset -5m) without (foo,bar)`,
		exp: newRangeAggregationExpr(
			newLogRange(
				newMatcherExpr([]*labels.Matcher{{Type: labels.MatchEqual, Name: "app", Value: "foo"}}),
				5*time.Minute,
				newUnwrapExpr("bar", ""),
				newOffsetExpr(-5*time.Minute)),
			OpRangeTypeMax, &Grouping{Without: true, Groups: []string{"foo", "bar"}}, nil,
		),
	},
	{
		in: `sum without (foo) (
			quantile_over_time(.99998,{app="foo"} |= "bar" | json | latency >= 250ms or ( status_code < 500 and status_code > 200)
				| line_format "blip{{ .foo }}blop {{.status_code}}" | label_format foo=bar,status_code="buzz{{.bar}}" | unwrap duration_seconds(foo) [5m]
							) by (namespace,instance)
				)`,
		exp: mustNewVectorAggregationExpr(
			newRangeAggregationExpr(
				newLogRange(&PipelineExpr{
					Left: newMatcherExpr([]*labels.Matcher{{Type: labels.MatchEqual, Name: "app", Value: "foo"}}),
					MultiStages: MultiStageExpr{
						newLineFilterExpr(log.LineMatchEqual, "", "bar"),
						newLabelParserExpr(OpParserTypeJSON, ""),
						&LabelFilterExpr{
							LabelFilterer: log.NewOrLabelFilter(
								log.NewDurationLabelFilter(log.LabelFilterGreaterThanOrEqual, "latency", 250*time.Millisecond),
								log.NewAndLabelFilter(
									log.NewNumericLabelFilter(log.LabelFilterLesserThan, "status_code", 500.0),
									log.NewNumericLabelFilter(log.LabelFilterGreaterThan, "status_code", 200.0),
								),
							),
						},
						newLineFmtExpr("blip{{ .foo }}blop {{.status_code}}"),
						newLabelFmtExpr([]log.LabelFmt{
							log.NewRenameLabelFmt("foo", "bar"),
							log.NewTemplateLabelFmt("status_code", "buzz{{.bar}}"),
						}),
					},
				},
					5*time.Minute,
					newUnwrapExpr("foo", OpConvDurationSeconds),
					nil),
				OpRangeTypeQuantile, &Grouping{Without: false, Groups: []string{"namespace", "instance"}}, NewStringLabelFilter(".99998"),
			),
			OpTypeSum,
			&Grouping{Without: true, Groups: []string{"foo"}},
			nil,
		),
	},
	{
		in: `
			sum by (foo,bar) (
				quantile_over_time(0.99998,{app="foo"} |= "bar" | json | latency >= 250ms or ( status_code < 500 and status_code > 200)
					| line_format "blip{{ .foo }}blop {{.status_code}}" | label_format foo=bar,status_code="buzz{{.bar}}" | unwrap foo [5m]
								) by (namespace,instance)
					)
					+ ignoring (bar) group_left (foo)
					avg(
						avg_over_time({app="foo"} |= "bar" | json | latency >= 250ms or ( status_code < 500 and status_code > 200)
							| line_format "blip{{ .foo }}blop {{.status_code}}" | label_format foo=bar,status_code="buzz{{.bar}}" | unwrap foo [5m]
										) by (namespace,instance)
							) by (foo)
					`,
		exp: mustNewBinOpExpr(OpTypeAdd, &BinOpOptions{ReturnBool: false, VectorMatching: &VectorMatching{Card: CardManyToOne, Include: []string{"foo"}, On: false, MatchingLabels: []string{"bar"}}},
			mustNewVectorAggregationExpr(
				newRangeAggregationExpr(
					newLogRange(&PipelineExpr{
						Left: newMatcherExpr([]*labels.Matcher{{Type: labels.MatchEqual, Name: "app", Value: "foo"}}),
						MultiStages: MultiStageExpr{
							newLineFilterExpr(log.LineMatchEqual, "", "bar"),
							newLabelParserExpr(OpParserTypeJSON, ""),
							&LabelFilterExpr{
								LabelFilterer: log.NewOrLabelFilter(
									log.NewDurationLabelFilter(log.LabelFilterGreaterThanOrEqual, "latency", 250*time.Millisecond),
									log.NewAndLabelFilter(
										log.NewNumericLabelFilter(log.LabelFilterLesserThan, "status_code", 500.0),
										log.NewNumericLabelFilter(log.LabelFilterGreaterThan, "status_code", 200.0),
									),
								),
							},
							newLineFmtExpr("blip{{ .foo }}blop {{.status_code}}"),
							newLabelFmtExpr([]log.LabelFmt{
								log.NewRenameLabelFmt("foo", "bar"),
								log.NewTemplateLabelFmt("status_code", "buzz{{.bar}}"),
							}),
						},
					},
						5*time.Minute,
						newUnwrapExpr("foo", ""),
						nil),
					OpRangeTypeQuantile, &Grouping{Without: false, Groups: []string{"namespace", "instance"}}, NewStringLabelFilter("0.99998"),
				),
				OpTypeSum,
				&Grouping{Groups: []string{"foo", "bar"}},
				nil,
			),
			mustNewVectorAggregationExpr(
				newRangeAggregationExpr(
					newLogRange(&PipelineExpr{
						Left: newMatcherExpr([]*labels.Matcher{{Type: labels.MatchEqual, Name: "app", Value: "foo"}}),
						MultiStages: MultiStageExpr{
							newLineFilterExpr(log.LineMatchEqual, "", "bar"),
							newLabelParserExpr(OpParserTypeJSON, ""),
							&LabelFilterExpr{
								LabelFilterer: log.NewOrLabelFilter(
									log.NewDurationLabelFilter(log.LabelFilterGreaterThanOrEqual, "latency", 250*time.Millisecond),
									log.NewAndLabelFilter(
										log.NewNumericLabelFilter(log.LabelFilterLesserThan, "status_code", 500.0),
										log.NewNumericLabelFilter(log.LabelFilterGreaterThan, "status_code", 200.0),
									),
								),
							},
							newLineFmtExpr("blip{{ .foo }}blop {{.status_code}}"),
							newLabelFmtExpr([]log.LabelFmt{
								log.NewRenameLabelFmt("foo", "bar"),
								log.NewTemplateLabelFmt("status_code", "buzz{{.bar}}"),
							}),
						},
					},
						5*time.Minute,
						newUnwrapExpr("foo", ""),
						nil),
					OpRangeTypeAvg, &Grouping{Without: false, Groups: []string{"namespace", "instance"}}, nil,
				),
				OpTypeAvg,
				&Grouping{Groups: []string{"foo"}},
				nil,
			),
		),
	},
	{
		in: `
			sum by (app,machine) (count_over_time({app="foo"}[1m])) > bool on () group_right (app) sum by (app) (count_over_time({app="foo"}[1m]))
					`,
		exp: mustNewBinOpExpr(OpTypeGT, &BinOpOptions{ReturnBool: true, VectorMatching: &VectorMatching{Card: CardOneToMany, Include: []string{"app"}, On: true, MatchingLabels: nil}},
			mustNewVectorAggregationExpr(
				newRangeAggregationExpr(
					&LogRangeExpr{
						Left:     newMatcherExpr([]*labels.Matcher{{Type: labels.MatchEqual, Name: "app", Value: "foo"}}),
						Interval: 1 * time.Minute,
					},
					OpRangeTypeCount, nil, nil,
				),
				OpTypeSum,
				&Grouping{Groups: []string{"app", "machine"}},
				nil,
			),
			mustNewVectorAggregationExpr(
				newRangeAggregationExpr(
					&LogRangeExpr{
						Left:     newMatcherExpr([]*labels.Matcher{{Type: labels.MatchEqual, Name: "app", Value: "foo"}}),
						Interval: 1 * time.Minute,
					},
					OpRangeTypeCount, nil, nil,
				),
				OpTypeSum,
				&Grouping{Groups: []string{"app"}},
				nil,
			),
		),
	},
	{
		// ensure binary ops with two literals are reduced recursively when comparisons are used
		in:  `1 >= 1 > 1`,
		exp: &LiteralExpr{Val: 0},
	},
	{
		in:  `{foo="bar"} + {foo="bar"}`,
		err: logqlerr.NewParseError(`unexpected type for left leg of binary operation (+): *syntax.MatchersExpr`, 0, 0),
	},
	{
		in:  `sum(count_over_time({foo="bar"}[5m])) by (foo) or 1`,
		err: logqlerr.NewParseError(`unexpected literal for right leg of logical/set binary operation (or): 1.000000`, 0, 0),
	},
	{
		in: `count_over_time({ foo = "bar" }[12m]) or count_over_time({ foo = "bar" }[12m]) > 1`,
		exp: &BinOpExpr{
			Op: OpTypeOr,
			Opts: &BinOpOptions{
				ReturnBool:     false,
				VectorMatching: &VectorMatching{},
			},
			SampleExpr: &RangeAggregationExpr{
				Left: &LogRangeExpr{
					Left:     &MatchersExpr{Mts: []*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}},
					Interval: 12 * time.Minute,
				},
				Operation: "count_over_time",
			},
			RHS: &BinOpExpr{
				Op: OpTypeGT,
				Opts: &BinOpOptions{
					ReturnBool:     false,
					VectorMatching: &VectorMatching{Card: CardOneToOne},
				},
				SampleExpr: &RangeAggregationExpr{
					Left: &LogRangeExpr{
						Left:     &MatchersExpr{Mts: []*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")}},
						Interval: 12 * time.Minute,
					},
					Operation: "count_over_time",
				},
				RHS: &LiteralExpr{Val: 1},
			},
		},
	},
	{
		// bool modifiers are reduced-away between two literal legs
		in:  `1 > 1 > bool 1`,
		exp: &LiteralExpr{Val: 0},
	},
	{
		in:  `label_replace(vector(0), "foo", "bar", "", "")`,
		exp: mustNewLabelReplaceExpr(&VectorExpr{Val: 0, err: nil}, "foo", "bar", "", ""),
	},
	{
		// binop always includes vector matching. Default is `without ()`,
		// the zero value.
		in: `
			sum(count_over_time({foo="bar"}[5m])) or vector(1)
			`,
		exp: mustNewBinOpExpr(
			OpTypeOr,
			&BinOpOptions{
				VectorMatching: &VectorMatching{Card: CardOneToOne},
			},
			mustNewVectorAggregationExpr(newRangeAggregationExpr(
				&LogRangeExpr{
					Left: &MatchersExpr{
						Mts: []*labels.Matcher{
							mustNewMatcher(labels.MatchEqual, "foo", "bar"),
						},
					},
					Interval: 5 * time.Minute,
				}, OpRangeTypeCount, nil, nil),
				"sum",
				&Grouping{},
				nil,
			),
			NewVectorExpr("1"),
		),
	},
	{
		in: `{app="foo"} |= "foo" or "bar" |= "buzz" or "fizz"`,
		exp: &PipelineExpr{
			Left: newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "app", "foo")}),
			MultiStages: MultiStageExpr{
				&LineFilterExpr{
					Left: newOrLineFilterExpr(
						&LineFilterExpr{
							LineFilter: LineFilter{
								Ty:    log.LineMatchEqual,
								Match: "foo",
							},
						},
						&LineFilterExpr{
							LineFilter: LineFilter{
								Ty:    log.LineMatchEqual,
								Match: "bar",
							},
						}),
					LineFilter: LineFilter{
						Ty:    log.LineMatchEqual,
						Match: "buzz",
					},
					Or: &LineFilterExpr{
						LineFilter: LineFilter{
							Ty:    log.LineMatchEqual,
							Match: "fizz",
						},
						IsOrChild: true,
					},
					IsOrChild: false,
				},
			},
		},
	},
	{
		in: `{app="foo"} |> "foo" or "bar" or "baz"`,
		exp: &PipelineExpr{
			Left: newMatcherExpr([]*labels.Matcher{mustNewMatcher(labels.MatchEqual, "app", "foo")}),
			MultiStages: MultiStageExpr{
				&LineFilterExpr{
					LineFilter: LineFilter{
						Ty:    log.LineMatchPattern,
						Match: "foo",
					},
					Or: newOrLineFilterExpr(
						&LineFilterExpr{
							LineFilter: LineFilter{
								Ty:    log.LineMatchPattern,
								Match: "bar",
							},
							IsOrChild: true,
						},
						&LineFilterExpr{
							LineFilter: LineFilter{
								Ty:    log.LineMatchPattern,
								Match: "baz",
							},
							IsOrChild: true,
						}),
					IsOrChild: false,
				},
			},
		},
	},
}

func TestParse(t *testing.T) {
	for _, tc := range ParseTestCases {
		t.Run(tc.in, func(t *testing.T) {
			ast, err := ParseExpr(tc.in)
			require.Equal(t, tc.err, err)
			AssertExpressions(t, tc.exp, ast)
			// EqualExportedValues skips unexported fields, such as the labels of
			// drop and keep, so compare the rendered query as well.
			if tc.exp != nil {
				require.Equal(t, tc.exp.String(), ast.String())
			}
		})
	}
}

func TestParseMatchers(t *testing.T) {
	tests := []struct {
		input   string
		want    []*labels.Matcher
		wantErr bool
	}{
		{
			`{app="foo",cluster=~".+bar"}`,
			[]*labels.Matcher{
				mustNewMatcher(labels.MatchEqual, "app", "foo"),
				mustNewMatcher(labels.MatchRegexp, "cluster", ".+bar"),
			},
			false,
		},
		{
			`{app!="foo",cluster=~".+bar",bar!~".?boo"}`,
			[]*labels.Matcher{
				mustNewMatcher(labels.MatchNotEqual, "app", "foo"),
				mustNewMatcher(labels.MatchRegexp, "cluster", ".+bar"),
				mustNewMatcher(labels.MatchNotRegexp, "bar", ".?boo"),
			},
			false,
		},
		{
			`{app!="foo",cluster=~".+bar",bar!~".?boo"`,
			nil,
			true,
		},
		{
			`{app!="foo",cluster=~".+bar",bar!~".?boo"} |= "test"`,
			nil,
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := ParseMatchers(tt.input, true)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseMatchers() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if tt.want == nil {
				require.Nil(t, got)
			} else {
				AssertMatchers(t, tt.want, got)
			}
		})
	}
}

func TestIsParseError(t *testing.T) {
	tests := []struct {
		name  string
		errFn func() error
		want  bool
	}{
		{
			"bad query",
			func() error {
				_, err := ParseExpr(`{foo`)
				return err
			},
			true,
		},
		{
			"other error",
			func() error {
				return errors.New("")
			},
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := errors.Is(tt.errFn(), logqlerr.ErrParse); got != tt.want {
				t.Errorf("IsParseError() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_PipelineCombined(t *testing.T) {
	query := `{job="cortex-ops/query-frontend"} |= "logging.go" | logfmt | line_format "{{.msg}}" | regexp "(?P<method>\\w+) (?P<path>[\\w|/]+) \\((?P<status>\\d+?)\\) (?P<duration>.*)" | (duration > 1s or status==200) and method="POST" | line_format "{{.duration}}|{{.method}}|{{.status}}"`

	expr, err := ParseLogSelector(query, true)
	require.Nil(t, err)

	p, err := expr.Pipeline()
	require.Nil(t, err)
	sp := p.ForStream(labels.EmptyLabels())
	line, lbs, matches := sp.Process(0, log.UnsafeBytes{UnsafeData: []byte(`level=debug ts=2020-10-02T10:10:42.092268913Z caller=logging.go:66 traceID=a9d4d8a928d8db1 msg="POST /api/prom/api/v1/query_range (200) 1.5s"`)}, log.UnsafeLabels{})
	require.True(t, matches)
	require.Equal(
		t,
		labels.FromStrings("caller", "logging.go:66", "duration", "1.5s", "level", "debug", "method", "POST", "msg", "POST /api/prom/api/v1/query_range (200) 1.5s", "path", "/api/prom/api/v1/query_range", "status", "200", "traceID", "a9d4d8a928d8db1", "ts", "2020-10-02T10:10:42.092268913Z"),
		lbs.Labels(),
	)
	require.Equal(t, string([]byte(`1.5s|POST|200`)), string(line.UnsafeData))
}

func Benchmark_PipelineCombined(b *testing.B) {
	query := `{job="cortex-ops/query-frontend"} |= "logging.go" | logfmt | line_format "{{.msg}}" | regexp "(?P<method>\\w+) (?P<path>[\\w|/]+) \\((?P<status>\\d+?)\\) (?P<duration>.*)" | (duration > 1s or status==200) and method="POST" | line_format "{{.duration}}|{{.method}}|{{.status}}"`

	expr, err := ParseLogSelector(query, true)
	require.Nil(b, err)

	p, err := expr.Pipeline()
	require.Nil(b, err)
	sp := p.ForStream(labels.EmptyLabels())
	var (
		line    log.UnsafeBytes
		lbs     log.LabelsResult
		matches bool
	)
	in := []byte(`level=debug ts=2020-10-02T10:10:42.092268913Z caller=logging.go:66 traceID=a9d4d8a928d8db1 msg="POST /api/prom/api/v1/query_range (200) 1.5s"`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		line, lbs, matches = sp.Process(0, log.UnsafeBytes{UnsafeData: in}, log.UnsafeLabels{})
	}
	require.True(b, matches)
	require.Equal(
		b,
		labels.FromStrings("caller", "logging.go:66", "duration", "1.5s", "level", "debug", "method", "POST", "msg", "POST /api/prom/api/v1/query_range (200) 1.5s", "path", "/api/prom/api/v1/query_range", "status", "200", "traceID", "a9d4d8a928d8db1", "ts", "2020-10-02T10:10:42.092268913Z"),
		lbs.Labels(),
	)
	require.Equal(b, string([]byte(`1.5s|POST|200`)), string(line.UnsafeData))
}

func Benchmark_MetricPipelineCombined(b *testing.B) {
	query := `count_over_time({job="cortex-ops/query-frontend"} |= "logging.go" | logfmt | line_format "{{.msg}}" | regexp "(?P<method>\\w+) (?P<path>[\\w|/]+) \\((?P<status>\\d+?)\\) (?P<duration>.*)" | (duration > 1s or status==200) and method="POST" | line_format "{{.duration}}|{{.method}}|{{.status}}"[1m])`

	expr, err := ParseSampleExpr(query)
	require.Nil(b, err)

	extractor, err := expr.Extractor()
	require.Nil(b, err)

	sp := extractor.ForStream(labels.EmptyLabels())
	var (
		sample  log.ExtractedSample
		v       float64
		lbs     log.LabelsResult
		matches bool
	)
	in := []byte(
		`level=debug ts=2020-10-02T10:10:42.092268913Z caller=logging.go:66 traceID=a9d4d8a928d8db1 msg="POST /api/prom/api/v1/query_range (200) 1.5s"`,
	)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sample, matches = sp.Process(0, log.UnsafeBytes{UnsafeData: in}, log.UnsafeLabels{})
	}

	v = sample.Value
	lbs = sample.Labels

	require.True(b, matches)
	require.Equal(
		b,
		labels.FromStrings(
			"caller",
			"logging.go:66",
			"duration",
			"1.5s",
			"level",
			"debug",
			"method",
			"POST",
			"msg",
			"POST /api/prom/api/v1/query_range (200) 1.5s",
			"path",
			"/api/prom/api/v1/query_range",
			"status",
			"200",
			"traceID",
			"a9d4d8a928d8db1",
			"ts",
			"2020-10-02T10:10:42.092268913Z",
		),
		lbs.Labels(),
	)
	require.Equal(b, 1.0, v)
}

var c []*labels.Matcher

func Benchmark_ParseMatchers(b *testing.B) {
	s := `{cpu="10",endpoint="https",instance="10.253.57.87:9100",job="node-exporter",mode="idle",namespace="observability",pod="node-exporter-l454v",service="node-exporter"}`
	var err error
	for n := 0; n < b.N; n++ {
		c, err = ParseMatchers(s, true)
		require.NoError(b, err)
	}
}

var lbs labels.Labels

func Benchmark_CompareParseLabels(b *testing.B) {
	s := `{cpu="10",endpoint="https",instance="10.253.57.87:9100",job="node-exporter",mode="idle",namespace="observability",pod="node-exporter-l454v",service="node-exporter"}`
	var err error
	b.Run("logql", func(b *testing.B) {
		for n := 0; n < b.N; n++ {
			c, err = ParseMatchers(s, true)
			require.NoError(b, err)
		}
	})
	b.Run("promql", func(b *testing.B) {
		for n := 0; n < b.N; n++ {
			lbs, err = ParseLabels(s)
			require.NoError(b, err)
		}
	})
}

func TestParseSampleExpr_equalityMatcher(t *testing.T) {
	for _, tc := range []struct {
		in  string
		err error
	}{
		{
			in: `count_over_time({foo="bar"}[5m])`,
		},
		{
			in:  `count_over_time({foo!="bar"}[5m])`,
			err: logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0),
		},
		{
			in: `count_over_time({app="baz", foo!="bar"}[5m])`,
		},
		{
			in: `count_over_time({app=~".+"}[5m])`,
		},
		{
			in:  `count_over_time({app=~".*"}[5m])`,
			err: logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0),
		},
		{
			in: `count_over_time({app=~"bar|baz"}[5m])`,
		},
		{
			in:  `count_over_time({app!~"bar|baz"}[5m])`,
			err: logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0),
		},
		{
			in:  `1 + count_over_time({app=~".*"}[5m])`,
			err: logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0),
		},
		{
			in:  `1 + count_over_time({app=~".+"}[5m]) + count_over_time({app=~".*"}[5m])`,
			err: logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0),
		},
		{
			in: `1 + count_over_time({app=~".+"}[5m]) + count_over_time({app=~".+"}[5m])`,
		},
		{
			in:  `1 + count_over_time({app=~".+"}[5m]) + count_over_time({app=~".*"}[5m]) + 1`,
			err: logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0),
		},
		{
			in: `1 + count_over_time({app=~".+"}[5m]) + count_over_time({app=~".+"}[5m]) + 1`,
		},
		{
			in: `approx_count_distinct(mac, {foo="bar"}[1d])`,
		},
		{
			in: `approx_count_distinct(mac, {foo="bar"}[1d]) by ()`,
		},
		{
			in: `approx_count_distinct(mac, {foo="bar"}[1d]) by (version)`,
		},
		{
			in:  `approx_count_distinct(mac, {}[1d])`,
			err: logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0),
		},
		{
			in:  `approx_count_distinct(mac, {}[1d]) by (version)`,
			err: logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0),
		},
		{
			in:  `approx_count_distinct(mac, {foo!="bar"}[1d]) by (version)`,
			err: logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0),
		},
		{
			in:  `count without (rate({namespace="apps"}[15s]))`,
			err: logqlerr.NewParseError("syntax error: unexpected RATE, expecting IDENTIFIER or )", 1, 16),
		},
	} {
		t.Run(tc.in, func(t *testing.T) {
			_, err := ParseSampleExpr(tc.in)
			require.Equal(t, tc.err, err)
		})
	}
}

func TestParseLogSelectorExpr_equalityMatcher(t *testing.T) {
	for _, tc := range []struct {
		in  string
		err error
	}{
		{
			in: `{foo="bar"}`,
		},
		{
			in:  `{foo!="bar"}`,
			err: logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0),
		},
		{
			in: `{app="baz", foo!="bar"}`,
		},
		{
			in: `{app=~".+"}`,
		},
		{
			in:  `{app=~".*"}`,
			err: logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0),
		},
		{
			in: `{foo=~"bar|baz"}`,
		},
		{
			in:  `{foo!~"bar|baz"}`,
			err: logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0),
		},
	} {
		t.Run(tc.in, func(t *testing.T) {
			_, err := ParseLogSelector(tc.in, true)
			require.Equal(t, tc.err, err)
		})
	}
}

func TestParseLabels(t *testing.T) {
	for _, tc := range []struct {
		desc   string
		input  string
		output labels.Labels
	}{
		{
			desc:   "basic",
			input:  `{job="foo"}`,
			output: labels.FromStrings("job", "foo"),
		},
		{
			desc:  "multiple labels, already sorted",
			input: `{env="a", job="foo"}`,
			output: labels.FromStrings(
				"env", "a",
				"job", "foo",
			),
		},
		{
			desc:  "multiple labels, not sorted",
			input: `{job="foo", env="a"}`,
			output: labels.FromStrings(
				"env", "a",
				"job", "foo",
			),
		},
		{
			desc:   "strip empty label value",
			input:  `{job="foo", bar=""}`,
			output: labels.FromStrings("job", "foo"),
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			got, _ := ParseLabels(tc.input)
			require.Equal(t, tc.output, got)
		})
	}
	input := strings.Repeat("a", 1<<24)
	_, err := ParseLabels(input)
	require.Error(t, err)
}

func TestNoOpLabelToString(t *testing.T) {
	logExpr := `{container_name="app"} | foo=~".*"`
	l, err := ParseLogSelector(logExpr, false)
	require.NoError(t, err)
	require.Equal(t, `{container_name="app"} | foo=~".*"`, l.String())

	stages, err := l.(*PipelineExpr).MultiStages.Stages()
	require.NoError(t, err)
	require.Len(t, stages, 0)
}

func TestParseSampleExpr_String(t *testing.T) {
	t.Run("it doesn't add escape characters when after getting parsed", func(t *testing.T) {
		query := `sum(rate({cluster="beep", namespace="boop"} | msg=~` + "`" + `.*?(GET|POST|PUT|DELETE|PATCH|HEAD|OPTIONS) /loki/api/(?i)(\d+[a-z]|[a-z]+\d)\w*/query_range` + "`" + `[1d]))`
		expr, err := ParseSampleExpr(query)
		require.NoError(t, err)

		require.Equal(t, query, expr.String())
	})

	t.Run("it removes escape characters after being parsed", func(t *testing.T) {
		query := `{cluster="beep", namespace="boop"} | msg=~"\\w.*"`
		expr, err := ParseExpr(query)
		require.NoError(t, err)

		// escaping is hard: the result is {cluster="beep", namespace="boop"} | msg=~`\w.*` which is equivalent to the original
		require.Equal(t, "{cluster=\"beep\", namespace=\"boop\"} | msg=~`\\w.*`", expr.String())
	})

	t.Run("it correctly surrounds regex containing backticks with double quotes", func(t *testing.T) {
		query := "{foo=\"bar\"} | logfmt | msg=~\"`.\\\"`\""
		expr, err := ParseExpr(query)
		require.NoError(t, err)
		require.Equal(t, query, expr.String())
	})
}

// TestParseUnreservedWordsAsLabelNames pins that `variants` and `of` are usable
// as label names. Reserving a word in the grammar makes every query over a
// stream that uses it as a label fail to parse, and `of` in particular is a
// tempting name for a future clause.
func TestParseUnreservedWordsAsLabelNames(t *testing.T) {
	for _, query := range []string{
		`{variants="a"}`,
		`{of="a"}`,
		`sum by (variants, of) (count_over_time({foo="bar"}[5m]))`,
		`{foo="bar"} | logfmt | of = "a" | variants = "b"`,
	} {
		t.Run(query, func(t *testing.T) {
			_, err := ParseExpr(query)
			require.NoError(t, err)
		})
	}
}

func TestParseExpr_ShouldValidateLabelComparison(t *testing.T) {
	t.Run("rejects converting comparisons against __error__ and __error_details__", func(t *testing.T) {
		operators := []string{">", ">=", "<", "<=", "!=", "==", "="}
		for _, label := range []string{"__error__", "__error_details__"} {
			for _, rhs := range []string{"0", "1s", "1MB"} {
				for _, op := range operators {
					query := fmt.Sprintf(`{app="foo"} | logfmt | %s %s %s`, label, op, rhs)
					t.Run(query, func(t *testing.T) {
						_, err := ParseExpr(query)
						require.Error(t, err)
						require.ErrorIs(t, err, logqlerr.ErrParse)
						require.Contains(t, err.Error(), label)
						require.Contains(t, err.Error(), "cannot be compared")
					})
				}
			}

			for _, op := range []string{"=", "!="} {
				query := fmt.Sprintf(`{app="foo"} | logfmt | %s %s ip("127.0.0.1")`, label, op)
				t.Run(query, func(t *testing.T) {
					_, err := ParseExpr(query)
					require.Error(t, err)
					require.ErrorIs(t, err, logqlerr.ErrParse)
					require.Contains(t, err.Error(), label)
					require.Contains(t, err.Error(), "cannot be compared")
				})
			}
		}

		for _, query := range []string{
			`{app="foo"} | logfmt | foo > 1 and __error__ > 0`,
			`{app="foo"} | logfmt | __error__ > 0 and foo > 1`,
			`{app="foo"} | logfmt | foo > 1 or __error__ > 0`,
			`{app="foo"} | logfmt | __error__ > 0 and __error_details__ > 0`,
			`count_over_time({app="foo"} | logfmt | __error__ > 0 [5m])`,
			`label_replace(count_over_time({app="foo"} | logfmt | __error__ > 0 [5m]), "foo", "bar", "src", "dst")`,
		} {
			t.Run(query, func(t *testing.T) {
				_, err := ParseExpr(query)
				require.Error(t, err)
				require.ErrorIs(t, err, logqlerr.ErrParse)
			})
		}
	})

	t.Run("rejects converting comparisons after unwrap", func(t *testing.T) {
		// __error__ is only ever set by the unwrap conversion itself for these
		// queries, so a filter placed after "| unwrap" is exactly where users
		// write the predicate.
		for _, query := range []string{
			`sum_over_time({app="foo"} | logfmt | unwrap bytes | __error__ > 0 [5m])`,
			`avg_over_time({app="foo"} | logfmt | unwrap duration(latency) | __error_details__ > 1s [5m])`,
			`sum_over_time({app="foo"} | logfmt | unwrap bytes | __error__ != ip("127.0.0.1") [5m])`,
			`quantile_over_time(0.99, {app="foo"} | logfmt | unwrap bytes | __error_details__ >= 1MB [5m])`,
		} {
			t.Run(query, func(t *testing.T) {
				_, err := ParseExpr(query)
				require.Error(t, err)
				require.ErrorIs(t, err, logqlerr.ErrParse)
				require.Contains(t, err.Error(), "cannot be compared")
			})
		}
	})

	t.Run("allows string comparisons against __error__ and __error_details__, and converting comparisons against ordinary labels", func(t *testing.T) {
		for _, query := range []string{
			`{app="foo"} | logfmt | __error__=""`,
			`{app="foo"} | logfmt | __error__!=""`,
			`{app="foo"} | logfmt | __error__=~".+"`,
			`{app="foo"} | logfmt | __error__!~".+"`,
			`{app="foo"} | logfmt | __error__="JSONParserErr"`,
			`{app="foo"} | logfmt | __error_details__=""`,
			`{app="foo"} | logfmt | latency > 1s`,
			`{app="foo"} | logfmt | latency <= 1s`,
			`{app="foo"} | logfmt | size == 1MB`,
			`sum_over_time({app="foo"} | logfmt | unwrap bytes [5m])`,
			`sum_over_time({app="foo"} | logfmt | unwrap bytes | __error__="" [5m])`,
			`sum_over_time({app="foo"} | logfmt | unwrap bytes | bytes > 1MB [5m])`,
		} {
			t.Run(query, func(t *testing.T) {
				_, err := ParseExpr(query)
				require.NoError(t, err)
			})
		}
	})
}
