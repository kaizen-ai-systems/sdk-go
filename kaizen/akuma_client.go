package kaizen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strings"
)

// AkumaClient is the client for Akuma API.
type AkumaClient struct {
	http *httpClient
}

// Query translates natural language to SQL.
func (c *AkumaClient) Query(ctx context.Context, req *AkumaQueryRequest) (*AkumaQueryResponse, error) {
	var body *AkumaQueryRequest
	if req != nil {
		copy := *req
		copy.MetricAction = ""
		body = &copy
	}
	data, err := c.http.post(ctx, "/v1/akuma/query", body)
	if err != nil {
		return nil, err
	}

	var resp AkumaQueryResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode akuma query response: %w", err)
	}
	return &resp, nil
}

// QueryInteractive runs a fresh query through the interactive Akuma protocol.
// To consume a needs_clarification response, use ConsumeClarification.
func (c *AkumaClient) QueryInteractive(ctx context.Context, req *AkumaInteractiveQueryRequest) (*AkumaInteractiveQueryResponse, error) {
	data, err := c.http.post(ctx, "/v1/akuma/queries/interactive", req)
	if err != nil {
		return nil, err
	}
	return parseAkumaInteractiveResponse(data)
}

// ConsumeClarification consumes a previously-issued clarification by selecting
// one of the offered options. The Idempotency field is required and is sent as
// the Idempotency-Key header. The first successful consume wins; same-key
// retries replay the persisted result; different-key retries are rejected with
// a 409 KaizenError.
func (c *AkumaClient) ConsumeClarification(ctx context.Context, req *AkumaInteractiveConsumeRequest) (*AkumaInteractiveQueryResponse, error) {
	if req == nil {
		return nil, &KaizenError{Message: "consume request is required", Code: "INVALID_REQUEST"}
	}
	if strings.TrimSpace(req.ClarificationToken) == "" {
		return nil, &KaizenError{Message: "clarificationToken is required", Code: "INVALID_REQUEST"}
	}
	if strings.TrimSpace(req.OptionID) == "" {
		return nil, &KaizenError{Message: "optionId is required", Code: "INVALID_REQUEST"}
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return nil, &KaizenError{Message: "IdempotencyKey is required for consume", Code: "INVALID_REQUEST"}
	}
	body := map[string]string{
		"clarificationToken": req.ClarificationToken,
		"optionId":           req.OptionID,
	}
	headers := map[string]string{"Idempotency-Key": req.IdempotencyKey}
	data, err := c.http.requestWithHeaders(ctx, "POST", "/v1/akuma/queries/interactive", body, headers)
	if err != nil {
		return nil, err
	}
	return parseAkumaInteractiveResponse(data)
}

// parseAkumaInteractiveResponse decodes and validates an interactive envelope.
// Strict shape rules: status required, result must be an object when present,
// completed/rejected require result, needs_clarification requires clarification
// with at least 2 options.
func parseAkumaInteractiveResponse(data []byte) (*AkumaInteractiveQueryResponse, error) {
	var rawEnvelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawEnvelope); err != nil || rawEnvelope == nil {
		var topLevel interface{}
		if topErr := json.Unmarshal(data, &topLevel); topErr != nil {
			return nil, &KaizenError{
				Message: fmt.Sprintf("decode interactive akuma query envelope: %v", err),
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
		return nil, &KaizenError{
			Message: "interactive query response must be an object",
			Code:    "INVALID_RESPONSE",
			Data:    map[string]interface{}{"response": topLevel},
		}
	}
	var status AkumaInteractiveQueryStatus
	if statusRaw, ok := rawEnvelope["status"]; ok {
		if err := json.Unmarshal(statusRaw, &status); err != nil {
			return nil, &KaizenError{
				Message: fmt.Sprintf("decode interactive akuma query envelope: %v", err),
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
	}
	if strings.TrimSpace(string(status)) == "" {
		return nil, &KaizenError{
			Message: "interactive query response missing status",
			Code:    "INVALID_RESPONSE",
			Data:    parseAPIErrorData(data),
		}
	}
	resultRaw, hasResult := rawEnvelope["result"]
	trimmedResult := bytes.TrimSpace(resultRaw)
	resp := AkumaInteractiveQueryResponse{Status: status, RawResponse: rawEnvelope}
	if metric := bytes.TrimSpace(rawEnvelope["metric"]); (status == AkumaInteractiveQueryStatusCompleted || status == AkumaInteractiveQueryStatusRejected || status == AkumaInteractiveQueryStatusNeedsClarification || status == AkumaInteractiveQueryStatusAbstained) && len(metric) > 0 && string(metric) != "null" {
		if err := json.Unmarshal(metric, &resp.Metric); err != nil {
			return nil, &KaizenError{Message: "decode interactive metric: " + err.Error(), Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
		}
	}
	// An abstained result may be null (spec §5.5); every other status keeps
	// rejecting a present-but-null result.
	if len(trimmedResult) > 0 && (status != AkumaInteractiveQueryStatusAbstained || string(trimmedResult) != "null") {
		if trimmedResult[0] != '{' {
			return nil, &KaizenError{
				Message: "interactive query response result must be an object",
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
		var queryResp AkumaQueryResponse
		if err := json.Unmarshal(trimmedResult, &queryResp); err != nil {
			return nil, &KaizenError{
				Message: fmt.Sprintf("decode interactive akuma query result: %v", err),
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
		resp.Result = &queryResp
	}
	clarificationRaw, hasClarification := rawEnvelope["clarification"]
	trimmedClarification := bytes.TrimSpace(clarificationRaw)
	// Only strictly parse the clarification payload for the needs_clarification
	// status. A forward-compat future status may ship a permissively-shaped
	// clarification field whose types differ from AkumaClarification; strictly
	// unmarshalling it would break forward compatibility. The raw envelope is
	// always on RawResponse for callers that want to inspect it. This matches
	// the Python SDK's behavior (human review #3 L1).
	if status == AkumaInteractiveQueryStatusNeedsClarification && len(trimmedClarification) > 0 {
		if trimmedClarification[0] != '{' {
			return nil, &KaizenError{
				Message: "interactive query response clarification must be an object",
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
		var clarification AkumaClarification
		if err := json.Unmarshal(trimmedClarification, &clarification); err != nil {
			return nil, &KaizenError{
				Message: fmt.Sprintf("decode interactive akuma clarification: %v", err),
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
		resp.Clarification = &clarification
	}
	// Provenance is only defined for completed results (PR 1c); like
	// clarification above, it is strictly parsed only for the status that
	// defines it so a future status can reshape the field without breaking
	// older SDKs. The raw envelope always carries it for inspection.
	provenanceRaw := bytes.TrimSpace(rawEnvelope["provenance"])
	if status == AkumaInteractiveQueryStatusCompleted && len(provenanceRaw) > 0 && string(provenanceRaw) != "null" {
		if provenanceRaw[0] != '{' {
			return nil, &KaizenError{
				Message: "interactive query response provenance must be an object",
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
		var provenance AkumaProvenance
		if err := json.Unmarshal(provenanceRaw, &provenance); err != nil {
			return nil, &KaizenError{
				Message: fmt.Sprintf("decode interactive akuma provenance: %v", err),
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
		// provenanceFidelity is the load-bearing field — without it a client
		// cannot tell full from limited provenance, so an empty value on a
		// completed envelope is a contract violation, not a tolerable gap.
		if strings.TrimSpace(string(provenance.ProvenanceFidelity)) == "" {
			return nil, &KaizenError{
				Message: "interactive query response provenance missing provenanceFidelity",
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
		// Contract: arrays are always present (possibly empty), never nil —
		// normalize so the typed payload honors that even if a field was
		// omitted upstream (Claude round-1 M1).
		normalizeAkumaProvenance(&provenance)
		resp.Provenance = &provenance
	}
	// Kai v1 confirmed-decode arrays are defined only for completed, rejected
	// and abstained; like provenance, a future status keeps them on
	// RawResponse alone.
	if status == AkumaInteractiveQueryStatusCompleted || status == AkumaInteractiveQueryStatusRejected || status == AkumaInteractiveQueryStatusAbstained {
		if err := parseAkumaConfirmedDecodeArrays(rawEnvelope, data, &resp); err != nil {
			return nil, err
		}
	}
	// The server attaches confirmed claims only to completed executions.
	if status == AkumaInteractiveQueryStatusRejected && len(resp.ConfirmedSemantics) > 0 {
		return nil, &KaizenError{Message: "interactive query rejected response must not include confirmedSemantics", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	// abstained withholds the answer: no confirmed claim, clarification,
	// provenance (not even null) or answer-bearing result. Its one result is
	// the oversized-replay placeholder: exactly an empty sql plus the
	// truncation warnings.
	if status == AkumaInteractiveQueryStatusAbstained {
		_, hasProvenance := rawEnvelope["provenance"]
		var problem string
		switch {
		case len(resp.ConfirmedSemantics) > 0:
			problem = "interactive query abstained response must not include confirmedSemantics"
		case hasClarification || hasProvenance:
			problem = "interactive query abstained response must not include clarification or provenance"
		case resp.Result != nil && !akumaAbstainedReplayPlaceholder(trimmedResult):
			problem = "interactive query abstained response must not include an answer"
		}
		if problem != "" {
			return nil, &KaizenError{Message: problem, Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
		}
	}
	if (resp.Status == AkumaInteractiveQueryStatusCompleted || resp.Status == AkumaInteractiveQueryStatusRejected) && !hasResult {
		return nil, &KaizenError{
			Message: "interactive query response missing result",
			Code:    "INVALID_RESPONSE",
			Data:    parseAPIErrorData(data),
		}
	}
	if resp.Status == AkumaInteractiveQueryStatusRejected && (resp.Result == nil || strings.TrimSpace(resp.Result.Error) == "") {
		return nil, &KaizenError{
			Message: "interactive query rejected response missing error",
			Code:    "INVALID_RESPONSE",
			Data:    parseAPIErrorData(data),
		}
	}
	if resp.Status == AkumaInteractiveQueryStatusCompleted && resp.Result != nil && strings.TrimSpace(resp.Result.Error) != "" {
		return nil, &KaizenError{
			Message: "interactive query completed response must not include error",
			Code:    "INVALID_RESPONSE",
			Data:    parseAPIErrorData(data),
		}
	}
	if resp.Status == AkumaInteractiveQueryStatusNeedsClarification {
		if !hasClarification || resp.Clarification == nil {
			return nil, &KaizenError{
				Message: "interactive query needs_clarification response missing clarification",
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
		if strings.TrimSpace(resp.Clarification.ClarificationToken) == "" {
			return nil, &KaizenError{
				Message: "interactive query needs_clarification response missing clarificationToken",
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
		if strings.TrimSpace(resp.Clarification.Question) == "" {
			return nil, &KaizenError{
				Message: "interactive query needs_clarification response missing question",
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
		if len(resp.Clarification.Options) < 2 || len(resp.Clarification.Options) > 4 {
			return nil, &KaizenError{
				Message: "interactive query needs_clarification response requires 2-4 options",
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
		for _, opt := range resp.Clarification.Options {
			if strings.TrimSpace(opt.ID) == "" || strings.TrimSpace(opt.Label) == "" {
				return nil, &KaizenError{
					Message: "interactive query needs_clarification option missing id or label",
					Code:    "INVALID_RESPONSE",
					Data:    parseAPIErrorData(data),
				}
			}
		}
		if strings.TrimSpace(resp.Clarification.ExpiresAt) == "" {
			return nil, &KaizenError{
				Message: "interactive query needs_clarification response missing expiresAt",
				Code:    "INVALID_RESPONSE",
				Data:    parseAPIErrorData(data),
			}
		}
	}
	return &resp, nil
}

// akumaConfirmedDecodeEntries returns the raw entries of an interactive
// confirmed-decode array: nil when absent or null, otherwise every entry,
// each a JSON object.
func akumaConfirmedDecodeEntries(rawEnvelope map[string]json.RawMessage, field string) ([]json.RawMessage, string) {
	raw := bytes.TrimSpace(rawEnvelope[field])
	if len(raw) == 0 || string(raw) == "null" {
		return nil, ""
	}
	var entries []json.RawMessage
	if raw[0] != '[' || json.Unmarshal(raw, &entries) != nil {
		return nil, "interactive query response " + field + " must be an array"
	}
	for _, entry := range entries {
		if trimmed := bytes.TrimSpace(entry); len(trimmed) == 0 || trimmed[0] != '{' {
			return nil, "interactive query response " + field + " entries must be objects"
		}
	}
	return entries, ""
}

// akumaRawMembers decodes a JSON object into its raw members; ok is false for
// any other JSON value.
func akumaRawMembers(raw []byte) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var members map[string]json.RawMessage
	if json.Unmarshal(trimmed, &members) != nil {
		return nil, false
	}
	return members, true
}

// akumaRawNull reports whether a member is absent or JSON null.
func akumaRawNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || string(trimmed) == "null"
}

// akumaDecodeExact decodes each named member into its destination. Every
// member must be present under its exact, case-sensitive wire key and
// non-null; struct decoding alone would also accept a differently-cased key.
func akumaDecodeExact(members map[string]json.RawMessage, fields map[string]interface{}) bool {
	for key, dst := range fields {
		raw := members[key]
		if akumaRawNull(raw) || json.Unmarshal(raw, dst) != nil {
			return false
		}
	}
	return true
}

// akumaExactKeys reports whether every member of the JSON object raw that
// encoding/json would bind to a field of t case-insensitively uses that
// field's exact wire key, recursing into struct fields and arrays of them, so
// "Verdict" or "Version" is never read as verdict or version. Other members
// are ignored like any unknown member; a type mismatch is left for
// json.Unmarshal to report.
func akumaExactKeys(raw []byte, t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	trimmed := bytes.TrimSpace(raw)
	if t.Kind() == reflect.Slice && len(trimmed) > 0 && trimmed[0] == '[' {
		var entries []json.RawMessage
		if json.Unmarshal(trimmed, &entries) != nil {
			return false
		}
		for _, entry := range entries {
			if !akumaExactKeys(entry, t.Elem()) {
				return false
			}
		}
		return true
	}
	if t.Kind() != reflect.Struct {
		return true
	}
	members, ok := akumaRawMembers(trimmed)
	if !ok {
		return true
	}
	for key, value := range members {
		for i := 0; i < t.NumField(); i++ {
			name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
			if name != "" && name != "-" && strings.EqualFold(key, name) && (key != name || !akumaExactKeys(value, t.Field(i).Type)) {
				return false
			}
		}
	}
	return true
}

// akumaUnmarshalExact decodes raw into out, refusing any member whose key
// matches one of out's wire keys only case-insensitively.
func akumaUnmarshalExact(raw []byte, out interface{}) bool {
	return json.Unmarshal(raw, out) == nil && akumaExactKeys(raw, reflect.TypeOf(out))
}

// akumaDecodeArray decodes an optional array member entry by entry: absent or
// null is nil, a present array (even empty) is non-nil, and anything else or
// any malformed entry is not ok.
func akumaDecodeArray[T any](raw json.RawMessage, decode func(json.RawMessage) (T, bool)) ([]T, bool) {
	if akumaRawNull(raw) {
		return nil, true
	}
	var entries []json.RawMessage
	if trimmed := bytes.TrimSpace(raw); trimmed[0] != '[' || json.Unmarshal(trimmed, &entries) != nil {
		return nil, false
	}
	out := make([]T, 0, len(entries))
	for _, entry := range entries {
		value, ok := decode(entry)
		if !ok {
			return nil, false
		}
		out = append(out, value)
	}
	return out, true
}

// akumaAnyBlank reports whether any value is empty or whitespace.
func akumaAnyBlank(values ...string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return true
		}
	}
	return false
}

// akumaDecodeConfirmedSemantic decodes a confirmed claim from its nine exact
// wire keys, each required: an integer version of at least 1 and eight
// non-empty strings.
func akumaDecodeConfirmedSemantic(entry json.RawMessage) (AkumaConfirmedSemantic, bool) {
	var s AkumaConfirmedSemantic
	members, ok := akumaRawMembers(entry)
	if !ok || !akumaDecodeExact(members, map[string]interface{}{
		"id": &s.ID, "version": &s.Version, "sourceSchema": &s.SourceSchema, "sourceTable": &s.SourceTable,
		"sourceColumn": &s.SourceColumn, "proofKind": &s.ProofKind, "confirmedBy": &s.ConfirmedBy,
		"confirmedAt": &s.ConfirmedAt, "promotionRecordDigest": &s.PromotionRecordDigest,
	}) {
		return s, false
	}
	return s, s.Version >= 1 && !akumaAnyBlank(s.ID, s.SourceSchema, s.SourceTable, s.SourceColumn,
		s.ProofKind, s.ConfirmedBy, s.ConfirmedAt, s.PromotionRecordDigest)
}

// akumaDecodeCheck decodes one verifier check: non-empty name, outcome and
// reason and a boolean truncated, all required.
func akumaDecodeCheck(entry json.RawMessage) (AkumaConfirmedDecodeCheck, bool) {
	var c AkumaConfirmedDecodeCheck
	members, ok := akumaRawMembers(entry)
	if !ok || !akumaDecodeExact(members, map[string]interface{}{
		"name": &c.Name, "outcome": &c.Outcome, "reason": &c.Reason, "truncated": &c.Truncated,
	}) {
		return c, false
	}
	return c, !akumaAnyBlank(c.Name, c.Outcome, c.Reason)
}

// akumaDecodeWarning decodes one Check warning: a required non-empty code,
// and when present (never null) an array of strings alternateLabelColumns
// and an integer competingScopeCount of at least 1.
func akumaDecodeWarning(entry json.RawMessage) (AkumaConfirmedDecodeWarning, bool) {
	var w AkumaConfirmedDecodeWarning
	members, ok := akumaRawMembers(entry)
	if !ok || !akumaDecodeExact(members, map[string]interface{}{"code": &w.Code}) || akumaAnyBlank(w.Code) {
		return w, false
	}
	if raw, present := members["alternateLabelColumns"]; present {
		var columns []*string
		if akumaRawNull(raw) || json.Unmarshal(raw, &columns) != nil {
			return w, false
		}
		w.AlternateLabelColumns = make([]string, 0, len(columns))
		for _, column := range columns {
			if column == nil {
				return w, false
			}
			w.AlternateLabelColumns = append(w.AlternateLabelColumns, *column)
		}
	}
	// A null count decodes to no change, so it fails the bound below.
	if raw, present := members["competingScopeCount"]; present && (json.Unmarshal(raw, &w.CompetingScopeCount) != nil || w.CompetingScopeCount < 1) {
		return w, false
	}
	return w, true
}

// akumaValidColumn requires all three names of a source column.
func akumaValidColumn(c *AkumaConfirmedDecodeColumn) bool {
	return c != nil && !akumaAnyBlank(c.SourceSchema, c.SourceTable, c.SourceColumn)
}

// akumaDecodeDrift decodes one drift entry: a non-empty reason, and an id,
// version (at least 1) and complete target whenever present.
func akumaDecodeDrift(entry json.RawMessage) (AkumaConfirmedDecodeDrift, bool) {
	var drift AkumaConfirmedDecodeDrift
	members, ok := akumaRawMembers(entry)
	if !ok || !akumaUnmarshalExact(entry, &drift) || akumaAnyBlank(drift.Reason) {
		return drift, false
	}
	if !akumaRawNull(members["id"]) && akumaAnyBlank(drift.ID) {
		return drift, false
	}
	if (drift.Version != nil && *drift.Version < 1) || (drift.Target != nil && !akumaValidColumn(drift.Target)) {
		return drift, false
	}
	return drift, true
}

// akumaValidTarget requires the seven names of a lookup binding.
func akumaValidTarget(t *AkumaConfirmedDecodeTarget) bool {
	return t != nil && !akumaAnyBlank(t.SourceSchema, t.SourceTable, t.SourceColumn,
		t.LookupSchema, t.LookupTable, t.CodeColumn, t.LabelColumn)
}

// akumaDecodeSelection decodes an owner selection from its exact wire keys:
// categoryOrScope must be present (a string, or null when scopeless) and
// codeToMeaning an object of strings. A null meaning is refused rather than
// read as ""; a genuine "" meaning is kept.
func akumaDecodeSelection(raw json.RawMessage) (AkumaConfirmedDecodeSelection, bool) {
	var s AkumaConfirmedDecodeSelection
	members, ok := akumaRawMembers(raw)
	if !ok {
		return s, false
	}
	scope, hasScope := members["categoryOrScope"]
	if !hasScope || json.Unmarshal(scope, &s.CategoryOrScope) != nil {
		return s, false
	}
	var meanings map[string]*string
	if trimmed := bytes.TrimSpace(members["codeToMeaning"]); len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &meanings) != nil {
		return s, false
	}
	s.CodeToMeaning = make(map[string]string, len(meanings))
	for code, meaning := range meanings {
		if meaning == nil {
			return s, false
		}
		s.CodeToMeaning[code] = *meaning
	}
	return s, true
}

// akumaValidDigests requires the five digests every decode carries.
func akumaValidDigests(d *AkumaConfirmedDecodeDigests) bool {
	return d != nil && !akumaAnyBlank(d.EvidenceDigest, d.ProposalDigest, d.VerificationDigest,
		d.ObjectSchemaFingerprint, d.TargetBindingDigest)
}

// akumaAbstainedReplayPlaceholder reports whether an abstained result is
// exactly the backend's oversized-replay placeholder: the two exact,
// case-sensitive keys sql (the empty string) and warnings (a non-empty array
// of non-blank strings), and no other member.
func akumaAbstainedReplayPlaceholder(raw []byte) bool {
	members, ok := akumaRawMembers(raw)
	if !ok || len(members) != 2 || string(bytes.TrimSpace(members["sql"])) != `""` {
		return false
	}
	var warnings []*string
	if json.Unmarshal(members["warnings"], &warnings) != nil || len(warnings) == 0 {
		return false
	}
	for _, warning := range warnings {
		if warning == nil || akumaAnyBlank(*warning) {
			return false
		}
	}
	return true
}

// parseAkumaConfirmedDecodeArrays decodes confirmedSemantics and
// driftedSemantics. A present array is typed strictly: every confirmed claim
// complete, every drift with its reason and well-formed optional members.
// Absent or null leaves the field nil.
func parseAkumaConfirmedDecodeArrays(rawEnvelope map[string]json.RawMessage, data []byte, resp *AkumaInteractiveQueryResponse) error {
	invalid := func(message string) error {
		return &KaizenError{Message: message, Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	confirmed, problem := akumaConfirmedDecodeEntries(rawEnvelope, "confirmedSemantics")
	if problem != "" {
		return invalid(problem)
	}
	if confirmed != nil {
		resp.ConfirmedSemantics = make([]AkumaConfirmedSemantic, 0, len(confirmed))
		for _, entry := range confirmed {
			semantic, ok := akumaDecodeConfirmedSemantic(entry)
			if !ok {
				return invalid("interactive query response confirmedSemantics entry incomplete")
			}
			resp.ConfirmedSemantics = append(resp.ConfirmedSemantics, semantic)
		}
	}
	drifted, problem := akumaConfirmedDecodeEntries(rawEnvelope, "driftedSemantics")
	if problem != "" {
		return invalid(problem)
	}
	if drifted != nil {
		resp.DriftedSemantics = make([]AkumaConfirmedDecodeDrift, 0, len(drifted))
		for _, entry := range drifted {
			drift, ok := akumaDecodeDrift(entry)
			if !ok {
				return invalid("interactive query response driftedSemantics entry malformed")
			}
			resp.DriftedSemantics = append(resp.DriftedSemantics, drift)
		}
	}
	return nil
}

// akumaConfirmedDecodesPath is a source's confirmed-decode route, with the
// source id path-escaped; an empty id is refused before any request.
func akumaConfirmedDecodesPath(sourceID, suffix string) (string, error) {
	if strings.TrimSpace(sourceID) == "" {
		return "", &KaizenError{Message: "sourceID is required", Code: "INVALID_REQUEST"}
	}
	return "/v1/akuma/sources/" + url.PathEscape(sourceID) + "/confirmed-decodes" + suffix, nil
}

// akumaConfirmedDecodeInvalid is an INVALID_RESPONSE for a confirmed-decode
// 2xx body.
func akumaConfirmedDecodeInvalid(message string, data []byte) error {
	return &KaizenError{Message: message, Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
}

// decodeAkumaConfirmedDecodeResponse decodes a confirmed-decode 2xx body,
// which must be a JSON object using out's exact, case-sensitive wire keys,
// returning its raw members.
func decodeAkumaConfirmedDecodeResponse(data []byte, out interface{}) (map[string]json.RawMessage, error) {
	members, ok := akumaRawMembers(data)
	if !ok {
		return nil, akumaConfirmedDecodeInvalid("confirmed decode response must be an object", data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return nil, akumaConfirmedDecodeInvalid("decode confirmed decode response: "+err.Error(), data)
	}
	if !akumaExactKeys(data, reflect.TypeOf(out)) {
		return nil, akumaConfirmedDecodeInvalid("confirmed decode response member keys must match their exact case", data)
	}
	return members, nil
}

// decodeAkumaConfirmedDecodeMutation decodes a Confirm or Revoke body, which
// must carry a complete confirmedDecode summary. The required replayed
// (boolean) and supersededVersion (null or an integer of at least 1) are read
// from their exact wire keys so an omitted one is never a zero value.
func decodeAkumaConfirmedDecodeMutation(data []byte) (*AkumaConfirmedDecodeMutationResponse, error) {
	var resp AkumaConfirmedDecodeMutationResponse
	members, err := decodeAkumaConfirmedDecodeResponse(data, &resp)
	if err != nil {
		return nil, err
	}
	d := &resp.ConfirmedDecode
	summary, ok := akumaRawMembers(members["confirmedDecode"])
	superseded, hasSuperseded := summary["supersededVersion"]
	if !ok || !akumaDecodeExact(summary, map[string]interface{}{"replayed": &d.Replayed}) ||
		!hasSuperseded || json.Unmarshal(superseded, &d.SupersededVersion) != nil {
		return nil, akumaConfirmedDecodeInvalid("confirmed decode response requires replayed and supersededVersion", data)
	}
	if akumaAnyBlank(d.ID, d.SourceID, d.State, d.ConfirmedAt) || d.Version < 1 ||
		(d.SupersededVersion != nil && *d.SupersededVersion < 1) || !akumaValidColumn(&d.Target) || !akumaValidDigests(&d.Digests) {
		return nil, akumaConfirmedDecodeInvalid("confirmed decode response missing a complete confirmedDecode", data)
	}
	return &resp, nil
}

// CheckConfirmedDecode verifies a lookup-table decode of a source column
// against the live source (default-off; database-backed keys only). Branch on
// Verdict: only DataCompatible returns a VerificationID to confirm.
func (c *AkumaClient) CheckConfirmedDecode(ctx context.Context, sourceID string, req *AkumaCheckConfirmedDecodeRequest) (*AkumaCheckConfirmedDecodeResponse, error) {
	path, err := akumaConfirmedDecodesPath(sourceID, "/check")
	if err != nil {
		return nil, err
	}
	if req == nil {
		return nil, &KaizenError{Message: "check request is required", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.post(ctx, path, req)
	if err != nil {
		return nil, err
	}
	var resp AkumaCheckConfirmedDecodeResponse
	members, err := decodeAkumaConfirmedDecodeResponse(data, &resp)
	if err != nil {
		return nil, err
	}
	// Every present check and warning entry is complete, for any verdict.
	checks, checksOK := akumaDecodeArray(members["checks"], akumaDecodeCheck)
	warnings, warningsOK := akumaDecodeArray(members["warnings"], akumaDecodeWarning)
	if !checksOK || !warningsOK {
		return nil, akumaConfirmedDecodeInvalid("confirmed decode check response has a malformed check or warning", data)
	}
	resp.Checks, resp.Warnings = checks, warnings
	switch resp.Verdict {
	case "":
		return nil, akumaConfirmedDecodeInvalid("confirmed decode check response missing verdict", data)
	case AkumaConfirmedDecodeVerdictDataCompatible:
		// An explicit expectedActiveVersion, including 0, is what Confirm sends.
		preview, previewOK := akumaDecodeSelection(members["preview"])
		if akumaAnyBlank(resp.VerificationID, resp.ExpiresAt) || resp.ExpectedActiveVersion == nil || *resp.ExpectedActiveVersion < 0 ||
			!akumaValidTarget(resp.Target) || !previewOK || resp.Warnings == nil || resp.Checks == nil || !akumaValidDigests(resp.Digests) {
			return nil, akumaConfirmedDecodeInvalid("confirmed decode DataCompatible response incomplete", data)
		}
		resp.Preview = &preview
	case AkumaConfirmedDecodeVerdictContradicted, AkumaConfirmedDecodeVerdictInconclusive:
		// failedCheck is present but may be empty; target is omitted when
		// unresolved, but a present one (never null) is complete.
		_, hasTarget := members["target"]
		if akumaAnyBlank(resp.Reason) || akumaRawNull(members["failedCheck"]) || resp.Checks == nil ||
			(hasTarget && !akumaValidTarget(resp.Target)) {
			return nil, akumaConfirmedDecodeInvalid("confirmed decode refusal response incomplete", data)
		}
	}
	if resp.Checks == nil {
		resp.Checks = []AkumaConfirmedDecodeCheck{}
	}
	return &resp, nil
}

// ConfirmConfirmedDecode confirms a DataCompatible Check. IdempotencyKey is
// required and sent as the Idempotency-Key header: a new confirmation is HTTP
// 201; a same-key, same-body retry replays it (HTTP 200, Replayed true).
func (c *AkumaClient) ConfirmConfirmedDecode(ctx context.Context, sourceID string, req *AkumaConfirmConfirmedDecodeRequest) (*AkumaConfirmedDecodeMutationResponse, error) {
	path, err := akumaConfirmedDecodesPath(sourceID, "/confirm")
	if err != nil {
		return nil, err
	}
	if req == nil || strings.TrimSpace(req.IdempotencyKey) == "" {
		return nil, &KaizenError{Message: "IdempotencyKey is required", Code: "INVALID_REQUEST"}
	}
	if strings.TrimSpace(req.VerificationID) == "" {
		return nil, &KaizenError{Message: "VerificationID is required", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.requestWithHeaders(ctx, "POST", path, req, map[string]string{"Idempotency-Key": req.IdempotencyKey})
	if err != nil {
		return nil, err
	}
	return decodeAkumaConfirmedDecodeMutation(data)
}

// RevokeConfirmedDecode revokes the active confirmed decode decodeID while it
// is still version req.ExpectedActiveVersion.
func (c *AkumaClient) RevokeConfirmedDecode(ctx context.Context, sourceID, decodeID string, req *AkumaRevokeConfirmedDecodeRequest) (*AkumaConfirmedDecodeMutationResponse, error) {
	if strings.TrimSpace(decodeID) == "" {
		return nil, &KaizenError{Message: "decodeID is required", Code: "INVALID_REQUEST"}
	}
	path, err := akumaConfirmedDecodesPath(sourceID, "/"+url.PathEscape(decodeID)+"/revoke")
	if err != nil {
		return nil, err
	}
	if req == nil {
		return nil, &KaizenError{Message: "revoke request is required", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.post(ctx, path, req)
	if err != nil {
		return nil, err
	}
	return decodeAkumaConfirmedDecodeMutation(data)
}

// ListConfirmedDecodes lists a source's active confirmed decodes, with the
// owner's meanings, and its drifted ones with a value-free reason.
func (c *AkumaClient) ListConfirmedDecodes(ctx context.Context, sourceID string) (*AkumaListConfirmedDecodesResponse, error) {
	path, err := akumaConfirmedDecodesPath(sourceID, "")
	if err != nil {
		return nil, err
	}
	data, err := c.http.get(ctx, path)
	if err != nil {
		return nil, err
	}
	var listed struct {
		Active  []json.RawMessage `json:"active"`
		Drifted []json.RawMessage `json:"drifted"`
	}
	members, err := decodeAkumaConfirmedDecodeResponse(data, &listed)
	if err != nil {
		return nil, err
	}
	// Both arrays are required: a body without them is not an empty inventory.
	for _, field := range []string{"active", "drifted"} {
		if raw := bytes.TrimSpace(members[field]); len(raw) == 0 || raw[0] != '[' {
			return nil, akumaConfirmedDecodeInvalid("confirmed decode list response requires active and drifted arrays", data)
		}
	}
	resp := AkumaListConfirmedDecodesResponse{
		Active:  make([]AkumaActiveConfirmedDecode, 0, len(listed.Active)),
		Drifted: make([]AkumaConfirmedDecodeDrift, 0, len(listed.Drifted)),
	}
	for _, entry := range listed.Active {
		var a AkumaActiveConfirmedDecode
		entryMembers, ok := akumaRawMembers(entry)
		if ok && !akumaUnmarshalExact(entry, &a) {
			ok = false
		}
		if ok {
			a.Selection, ok = akumaDecodeSelection(entryMembers["selection"])
		}
		if !ok || akumaAnyBlank(a.ID, a.ConfirmedAt) || a.Version < 1 || !akumaValidTarget(&a.Target) || !akumaValidDigests(&a.Digests) {
			return nil, akumaConfirmedDecodeInvalid("confirmed decode list active entry incomplete", data)
		}
		resp.Active = append(resp.Active, a)
	}
	for _, entry := range listed.Drifted {
		drift, ok := akumaDecodeDrift(entry)
		if !ok {
			return nil, akumaConfirmedDecodeInvalid("confirmed decode list drifted entry malformed", data)
		}
		resp.Drifted = append(resp.Drifted, drift)
	}
	return &resp, nil
}

// Explain explains a SQL query in plain English.
func (c *AkumaClient) Explain(ctx context.Context, sql string) (*AkumaExplainResponse, error) {
	data, err := c.http.post(ctx, "/v1/akuma/explain", map[string]string{"sql": sql})
	if err != nil {
		return nil, err
	}

	var resp AkumaExplainResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode akuma explain response: %w", err)
	}
	return &resp, nil
}

// SetSchema persists a manual schema source used by Akuma query generation.
func (c *AkumaClient) SetSchema(ctx context.Context, req *AkumaSchemaRequest) (*AkumaSchemaResponse, error) {
	data, err := c.http.post(ctx, "/v1/akuma/schema", req)
	if err != nil {
		return nil, err
	}

	var resp AkumaSchemaResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode akuma schema response: %w", err)
	}
	return &resp, nil
}

// ListSources lists persisted Akuma data sources.
func (c *AkumaClient) ListSources(ctx context.Context) (*AkumaSourcesResponse, error) {
	data, err := c.http.get(ctx, "/v1/akuma/sources")
	if err != nil {
		return nil, err
	}

	var resp AkumaSourcesResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode akuma sources response: %w", err)
	}
	return &resp, nil
}

// CreateSource creates a live Akuma data source.
func (c *AkumaClient) CreateSource(ctx context.Context, req *AkumaCreateSourceRequest) (*AkumaSourceMutationResponse, error) {
	data, err := c.http.post(ctx, "/v1/akuma/sources", req)
	if err != nil {
		return nil, err
	}

	var resp AkumaSourceMutationResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode akuma source mutation response: %w", err)
	}
	return &resp, nil
}

// DeleteSource deletes a persisted Akuma data source.
func (c *AkumaClient) DeleteSource(ctx context.Context, sourceID string) (*AkumaSourceMutationResponse, error) {
	data, err := c.http.request(ctx, "DELETE", fmt.Sprintf("/v1/akuma/sources/%s", sourceID), nil)
	if err != nil {
		return nil, err
	}

	var resp AkumaSourceMutationResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode akuma source delete response: %w", err)
	}
	return &resp, nil
}

// SyncSource triggers an immediate live sync for a persisted Akuma data source.
func (c *AkumaClient) SyncSource(ctx context.Context, sourceID string) (*AkumaSourceMutationResponse, error) {
	data, err := c.http.post(ctx, fmt.Sprintf("/v1/akuma/sources/%s/sync", sourceID), map[string]any{})
	if err != nil {
		return nil, err
	}

	var resp AkumaSourceMutationResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode akuma source sync response: %w", err)
	}
	return &resp, nil
}

// CreateMetricDefinition saves a completed proposal or restores an owned version.
func (c *AkumaClient) CreateMetricDefinition(ctx context.Context, req *AkumaCreateMetricDefinitionRequest) (*AkumaCreateMetricDefinitionResponse, error) {
	if req == nil || strings.TrimSpace(req.IdempotencyKey) == "" {
		return nil, &KaizenError{Message: "IdempotencyKey is required", Code: "INVALID_REQUEST"}
	}
	body := map[string]any{"sourceId": req.SourceID}
	if req.ClarificationToken != "" {
		body["clarificationToken"] = req.ClarificationToken
	} else {
		body["term"] = req.Term
		body["restoreVersion"] = req.RestoreVersion
		body["expectedActiveVersion"] = req.ExpectedActiveVersion
	}
	data, err := c.http.requestWithHeaders(ctx, "POST", "/v1/akuma/metric-definitions", body, map[string]string{"Idempotency-Key": req.IdempotencyKey})
	if err != nil {
		return nil, err
	}
	var resp AkumaCreateMetricDefinitionResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode metric definition: %w", err)
	}
	return &resp, nil
}
func (c *AkumaClient) ListMetricDefinitions(ctx context.Context, sourceID string) (*AkumaListMetricDefinitionsResponse, error) {
	data, err := c.http.get(ctx, "/v1/akuma/metric-definitions?sourceId="+url.QueryEscape(sourceID))
	if err != nil {
		return nil, err
	}
	var resp AkumaListMetricDefinitionsResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode metric definitions: %w", err)
	}
	return &resp, nil
}
func (c *AkumaClient) ForgetMetricDefinition(ctx context.Context, id string) (*AkumaForgetMetricDefinitionResponse, error) {
	data, err := c.http.request(ctx, "DELETE", "/v1/akuma/metric-definitions/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	var resp AkumaForgetMetricDefinitionResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode forgotten metric definition: %w", err)
	}
	return &resp, nil
}
