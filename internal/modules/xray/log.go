package xray

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/akastrmix/akastr-agent/internal/module"
	"github.com/akastrmix/akastr-agent/internal/protocol"
)

const (
	LogRequestType = "xray.log"
	LogResultType  = "xray.log.result"

	codeLogUnavailable = "xray_log_unavailable"
	logLines           = 200
	maxLogText         = 256 << 10
	logTimeout         = 20 * time.Second
)

// LogQuery answers xray.log with the last lines Xray and its service wrote,
// the access log aside, for the owner to see why it fails.
type LogQuery struct{ m *Module }

var _ module.Queries = LogQuery{}

func NewLogQuery(m *Module) LogQuery { return LogQuery{m} }

type logRequest struct {
	RequestID string `json:"request_id"`
}

type logResult struct {
	RequestID string `json:"request_id"`
	ErrorCode string `json:"error_code"`
	Text      string `json:"text"`
}

func DecodeLogRequest(raw json.RawMessage) (string, error) {
	request, err := protocol.DecodeStrict[logRequest](raw, LogRequestType, "request_id")
	if err == nil && !protocol.ValidUUID(request.RequestID) {
		err = errors.New("xray log request is invalid")
	}
	return request.RequestID, err
}

func (LogQuery) Types() (string, string) { return LogRequestType, LogResultType }

func (LogQuery) Validate(body json.RawMessage) error {
	_, err := DecodeLogRequest(body)
	return err
}

func (q LogQuery) Answer(ctx context.Context, body json.RawMessage) any {
	id, err := DecodeLogRequest(body)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, logTimeout)
	defer cancel()
	text, err := q.m.host.output(ctx, logLines)
	if err != nil {
		slog.Warn("Xray log unavailable", "error", err.Error())
		return logResult{RequestID: id, ErrorCode: codeLogUnavailable}
	}
	return fitLog(logResult{RequestID: id, Text: mask(strings.ToValidUTF8(text, "�"), q.m.stored().document)})
}

// fitLog drops the oldest lines until the text is within its limit and the
// answer, whose escaping can make it several times larger, fits one message.
func fitLog(result logResult) logResult {
	lines := strings.SplitAfter(result.Text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	lines = lines[max(0, len(lines)-logLines):]
	for {
		result.Text = strings.Join(lines, "")
		encoded, err := protocol.Encode(LogResultType, result)
		if len(lines) == 0 || (len(result.Text) <= maxLogText && err == nil && len(encoded) <= protocol.MaxMessage) {
			return result
		}
		lines = lines[(len(lines)+9)/10:]
	}
}
