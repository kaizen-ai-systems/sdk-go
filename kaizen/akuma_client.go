package kaizen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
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
	if code, exists := rawEnvelope["code"]; exists && (akumaRawNull(code) || json.Unmarshal(code, &resp.Code) != nil) {
		return nil, &KaizenError{Message: "invalid interactive response code", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	if raw, exists := rawEnvelope["tenantScope"]; exists {
		receipt, ok := akumaDecodeTenantScope(raw)
		if status != AkumaInteractiveQueryStatusCompleted || !ok || resp.Code != "" {
			return nil, &KaizenError{Message: "invalid interactive tenantScope", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
		}
		resp.TenantScope = receipt
	}
	if status == AkumaInteractiveQueryStatusCompleted && resp.Code == "tenant_scope_unproven" {
		return nil, &KaizenError{Message: "completed query cannot have unproven tenant scope", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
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
	if t.Kind() != reflect.Struct || len(trimmed) == 0 || trimmed[0] != '{' {
		return true
	}
	// These nested objects are decoded with their parent. Check their keys
	// before encoding/json can merge repeated targets or dictionaries.
	var members map[string]json.RawMessage
	var ok bool
	switch t {
	case reflect.TypeOf(AkumaConfirmedDecodeSelection{}), reflect.TypeOf(AkumaConfirmedDecodeSummary{}):
		members, ok = akumaUniqueMembers[json.RawMessage](trimmed)
	default:
		members, ok = akumaRawMembers(trimmed)
	}
	if !ok {
		return false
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
	return akumaExactKeys(raw, reflect.TypeOf(out)) && json.Unmarshal(raw, out) == nil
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
// and positive counts.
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
	if raw, present := members["unusedDeclaredCodeCount"]; present && (json.Unmarshal(raw, &w.UnusedDeclaredCodeCount) != nil || w.UnusedDeclaredCodeCount < 1) {
		return w, false
	}
	return w, true
}

// Read a single object from the enclosing response, rejecting repeated
// decoded names before a map or struct can merge their values.
func akumaUniqueMembers[T any](raw json.RawMessage) (map[string]T, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	members := make(map[string]T)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return nil, false
		}
		var value T
		if _, duplicate := members[name]; duplicate || dec.Decode(&value) != nil {
			return nil, false
		}
		members[name] = value
	}
	_, err := dec.Token()
	return members, err == nil
}

// Only omission denotes a legacy lookup. Decode kind independently because
// unmarshalling null into an already populated string leaves it unchanged.
func akumaTargetMembers(raw json.RawMessage, kind string) (map[string]json.RawMessage, bool) {
	members, ok := akumaUniqueMembers[json.RawMessage](raw)
	if !ok || members["kind"] == nil {
		return members, ok && kind == ""
	}
	var wireKind string
	if !akumaDecodeExact(members, map[string]interface{}{"kind": &wireKind}) || wireKind != kind {
		return nil, false
	}
	return members, wireKind == "lookup_table" || (wireKind == "inline_dictionary" && members["categoryOrScope"] == nil)
}

func akumaValidColumn(c *AkumaConfirmedDecodeColumn, raw json.RawMessage) bool {
	if c == nil || akumaAnyBlank(c.SourceSchema, c.SourceTable, c.SourceColumn) {
		return false
	}
	_, ok := akumaTargetMembers(raw, c.Kind)
	return ok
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
	if (drift.Version != nil && *drift.Version < 1) || (drift.Target != nil && !akumaValidColumn(drift.Target, members["target"])) {
		return drift, false
	}
	return drift, true
}

func akumaValidTarget(t *AkumaConfirmedDecodeTarget, raw json.RawMessage) bool {
	if t == nil || akumaAnyBlank(t.SourceSchema, t.SourceTable, t.SourceColumn) {
		return false
	}
	members, ok := akumaTargetMembers(raw, t.Kind)
	if !ok {
		return false
	}
	if t.Kind != "inline_dictionary" {
		return !akumaAnyBlank(t.LookupSchema, t.LookupTable, t.CodeColumn, t.LabelColumn)
	}
	for _, field := range []string{"lookupSchema", "lookupTable", "codeColumn", "labelColumn", "scopeColumn"} {
		if _, present := members[field]; present {
			return false
		}
	}
	return t.LookupSchema == "" && t.LookupTable == "" && t.CodeColumn == "" && t.LabelColumn == "" && t.ScopeColumn == ""
}

func akumaValidInlineDictionary(pairs map[string]string) bool {
	valid := func(v string, limit int) bool {
		return len(v) <= limit && utf8.ValidString(v) && strings.TrimSpace(v) != "" && !strings.ContainsRune(v, 0)
	}
	if len(pairs) < 1 || len(pairs) > 100 {
		return false
	}
	for code, label := range pairs {
		if !valid(code, 64) || !valid(label, 128) {
			return false
		}
	}
	return true
}

// encoding/json replaces malformed UTF-8 and unpaired surrogates with U+FFFD.
// Check the original bytes so a genuine U+FFFD remains a distinct valid code.
func akumaValidInlineUnicode(raw json.RawMessage) bool {
	if !utf8.Valid(raw) {
		return false
	}
	var high rune
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || i+1 >= len(raw) || raw[i+1] != 'u' {
			if high != 0 {
				return false
			}
			if raw[i] == '\\' {
				i++ // Skip escaped backslashes, quotes and other short escapes.
			}
			continue
		}
		if i+6 > len(raw) {
			return false
		}
		n, err := strconv.ParseUint(string(raw[i+2:i+6]), 16, 16)
		if err != nil {
			return false
		}
		i += 5
		if high != 0 {
			if utf16.DecodeRune(high, rune(n)) == utf8.RuneError {
				return false
			}
			high = 0
		} else if utf16.IsSurrogate(rune(n)) {
			high = rune(n)
		}
	}
	return high == 0
}

// akumaDecodeSelection decodes an owner selection from its exact wire keys:
// categoryOrScope must be present (a string, or null when scopeless) and
// codeToMeaning an object of strings. A null meaning is refused rather than
// read as ""; a genuine "" meaning is kept.
func akumaDecodeSelection(raw json.RawMessage, target *AkumaConfirmedDecodeTarget) (AkumaConfirmedDecodeSelection, bool) {
	var s AkumaConfirmedDecodeSelection
	members, ok := akumaUniqueMembers[json.RawMessage](raw)
	if !ok {
		return s, false
	}
	scope, hasScope := members["categoryOrScope"]
	if !hasScope || json.Unmarshal(scope, &s.CategoryOrScope) != nil {
		return s, false
	}
	inline := target != nil && target.Kind == "inline_dictionary"
	dictionary := members["codeToMeaning"]
	var meanings map[string]*string
	if inline {
		if s.CategoryOrScope != nil || !akumaValidInlineUnicode(dictionary) {
			return s, false
		}
		if meanings, ok = akumaUniqueMembers[*string](dictionary); !ok {
			return s, false
		}
	} else if json.Unmarshal(dictionary, &meanings) != nil || len(meanings) == 0 || len(meanings) > 250 {
		return s, false
	}
	s.CodeToMeaning = make(map[string]string, len(meanings))
	for code, meaning := range meanings {
		if meaning == nil {
			return s, false
		}
		s.CodeToMeaning[code] = *meaning
	}
	if inline && !akumaValidInlineDictionary(s.CodeToMeaning) {
		return s, false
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

func akumaTenantPath(sourceID, resource string) (string, error) {
	if sourceID == "" || sourceID == "." || sourceID == ".." || strings.ContainsAny(sourceID, "/?#") || strings.IndexFunc(sourceID, unicode.IsSpace) >= 0 {
		return "", &KaizenError{Message: "invalid sourceID", Code: "INVALID_REQUEST"}
	}
	return "/v1/akuma/sources/" + url.PathEscape(sourceID) + "/" + resource, nil
}

func (p *AkumaTenantPolicyInput) valid() bool {
	for _, names := range [][]string{p.AllowedTables, p.SharedReferenceTables, p.SharedReferenceSchemas} {
		if len(names) > 100 {
			return false
		}
		seen := make(map[string]bool, len(names))
		for _, name := range names {
			if seen[name] || akumaAnyBlank(name) {
				return false
			}
			seen[name] = true
		}
	}
	switch p.Mode {
	case "column_scope":
		return p.TenantColumn != nil && !akumaAnyBlank(*p.TenantColumn) && p.TenantValueType != nil &&
			(*p.TenantValueType == "text" || *p.TenantValueType == "uuid" || *p.TenantValueType == "int64") &&
			(p.RLSSessionSetting == nil || !akumaAnyBlank(*p.RLSSessionSetting)) &&
			p.TenantSchemaPrefix == nil && len(p.SharedReferenceSchemas) == 0
	case "schema_per_tenant":
		return p.TenantColumn == nil && p.TenantValueType == nil && p.RLSSessionSetting == nil &&
			len(p.AllowedTables) == 0 && len(p.SharedReferenceTables) == 0 &&
			(p.TenantSchemaPrefix == nil || !akumaAnyBlank(*p.TenantSchemaPrefix))
	}
	return false
}

func parseAkumaTenantPolicy(data []byte) (*AkumaSourceTenantPolicy, error) {
	var policy AkumaSourceTenantPolicy
	members, ok := akumaRawMembers(data)
	// A JSON null has a non-nil RawMessage, unlike an omitted policy field.
	if !ok || members["tenantColumn"] == nil || members["tenantValueType"] == nil ||
		members["rlsSessionSetting"] == nil || members["tenantSchemaPrefix"] == nil ||
		!akumaUnmarshalExact(data, &policy.AkumaTenantPolicyInput) || !policy.valid() ||
		policy.AllowedTables == nil || policy.SharedReferenceTables == nil || policy.SharedReferenceSchemas == nil ||
		!akumaDecodeExact(members, map[string]interface{}{
			"sourceId": &policy.SourceID, "policyRevision": &policy.PolicyRevision,
			"createdAt": &policy.CreatedAt, "updatedAt": &policy.UpdatedAt,
		}) || policy.PolicyRevision < 1 || akumaAnyBlank(policy.SourceID, policy.CreatedAt, policy.UpdatedAt) {
		return nil, &KaizenError{Message: "invalid tenant policy response", Code: "INVALID_RESPONSE"}
	}
	return &policy, nil
}

// GetTenantPolicy reads the source owner's current PostgreSQL tenant policy.
func (c *AkumaClient) GetTenantPolicy(ctx context.Context, sourceID string) (*AkumaSourceTenantPolicy, error) {
	path, err := akumaTenantPath(sourceID, "tenant-policy")
	if err != nil {
		return nil, err
	}
	data, err := c.http.get(ctx, path)
	if err != nil {
		return nil, err
	}
	return parseAkumaTenantPolicy(data)
}

// UpsertTenantPolicy replaces the policy and invalidates earlier tenant tokens.
func (c *AkumaClient) UpsertTenantPolicy(ctx context.Context, sourceID string, policy *AkumaTenantPolicyInput) (*AkumaSourceTenantPolicy, error) {
	path, err := akumaTenantPath(sourceID, "tenant-policy")
	if err != nil {
		return nil, err
	}
	if policy == nil || !policy.valid() {
		return nil, &KaizenError{Message: "invalid tenant policy", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.request(ctx, "PUT", path, policy)
	if err != nil {
		return nil, err
	}
	return parseAkumaTenantPolicy(data)
}

// DeleteTenantPolicy removes the policy and returns nil on HTTP 204.
func (c *AkumaClient) DeleteTenantPolicy(ctx context.Context, sourceID string) error {
	path, err := akumaTenantPath(sourceID, "tenant-policy")
	if err != nil {
		return err
	}
	return c.http.deleteNoContent(ctx, path)
}

// MintTenantToken creates a short-lived bearer token for interactive queries.
func (c *AkumaClient) MintTenantToken(ctx context.Context, sourceID string, req *AkumaTenantTokenRequest) (*AkumaTenantTokenResponse, error) {
	path, err := akumaTenantPath(sourceID, "tenant-tokens")
	if err != nil {
		return nil, err
	}
	if req == nil || (req.TenantValue == nil) == (req.TenantSchema == nil) ||
		req.TenantValue != nil && akumaAnyBlank(*req.TenantValue) ||
		req.TenantSchema != nil && akumaAnyBlank(*req.TenantSchema) ||
		req.TTLSeconds != nil && (*req.TTLSeconds < 60 || *req.TTLSeconds > 86400) {
		return nil, &KaizenError{Message: "invalid tenant token request", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.post(ctx, path, req)
	if err != nil {
		return nil, err
	}
	var token AkumaTenantTokenResponse
	if !akumaUnmarshalExact(data, &token) || !strings.HasPrefix(token.Token, "kzt_v1.") || akumaAnyBlank(token.SourceID, token.ExpiresAt) ||
		token.PolicyRevision < 1 || (token.Mode != "column_scope" && token.Mode != "schema_per_tenant") {
		return nil, &KaizenError{Message: "invalid tenant token response", Code: "INVALID_RESPONSE"}
	}
	return &token, nil
}

func akumaUnansweredWindow(value string) bool {
	return value == "24h" || value == "7d" || value == "30d"
}

func akumaDecodeUnansweredQuestion(raw json.RawMessage) (AkumaUnansweredQuestion, bool) {
	var q AkumaUnansweredQuestion
	fields, ok := akumaRawMembers(raw)
	if !ok || !akumaDecodeExact(fields, map[string]interface{}{
		"promptSha256": &q.PromptSHA256, "count": &q.Count, "distinctTenantCount": &q.DistinctTenantCount,
		"reason": &q.Reason, "scoped": &q.Scoped, "lastSeenAt": &q.LastSeenAt,
	}) || q.Count < 1 || q.DistinctTenantCount < 0 || akumaAnyBlank(q.LastSeenAt) {
		return q, false
	}
	// The key is required even when a sample is withheld.
	if json.Unmarshal(fields["samplePrompt"], &q.SamplePrompt) != nil || q.Scoped && q.SamplePrompt != nil {
		return q, false
	}
	return q, true
}

// ListUnansweredQuestions returns groups of unanswered prompts. Pass nil for default filters.
func (c *AkumaClient) ListUnansweredQuestions(ctx context.Context, sourceID string, req *AkumaListUnansweredQuestionsRequest) (*AkumaUnansweredQuestionsResponse, error) {
	path, err := akumaTenantPath(sourceID, "unanswered-questions")
	if err != nil {
		return nil, err
	}
	if req != nil {
		if req.Window != nil && !akumaUnansweredWindow(*req.Window) ||
			req.Scope != nil && *req.Scope != "all" && *req.Scope != "scoped" && *req.Scope != "unscoped" ||
			req.Limit != nil && (*req.Limit < 1 || *req.Limit > 100) {
			return nil, &KaizenError{Message: "invalid unanswered questions filters", Code: "INVALID_REQUEST"}
		}
		params := url.Values{}
		if req.Window != nil {
			params.Set("window", *req.Window)
		}
		if req.Scope != nil {
			params.Set("scope", *req.Scope)
		}
		if req.Limit != nil {
			params.Set("limit", strconv.Itoa(*req.Limit))
		}
		if len(params) > 0 {
			path += "?" + params.Encode()
		}
	}
	data, err := c.http.get(ctx, path)
	if err != nil {
		return nil, err
	}
	var result AkumaUnansweredQuestionsResponse
	fields, ok := akumaRawMembers(data)
	if ok && akumaDecodeExact(fields, map[string]interface{}{
		"sourceId": &result.SourceID, "window": &result.Window, "totalUnanswered": &result.TotalUnanswered,
	}) && !akumaAnyBlank(result.SourceID) && akumaUnansweredWindow(result.Window) && result.TotalUnanswered >= 0 {
		result.Questions, ok = akumaDecodeArray(fields["questions"], akumaDecodeUnansweredQuestion)
		if ok && result.Questions != nil {
			return &result, nil
		}
	}
	return nil, &KaizenError{Message: "invalid unanswered questions response", Code: "INVALID_RESPONSE"}
}

func akumaDecodeTenantScope(raw json.RawMessage) (*AkumaTenantScopeReceipt, bool) {
	var r AkumaTenantScopeReceipt
	fields, ok := akumaRawMembers(raw)
	if !ok || !akumaDecodeExact(fields, map[string]interface{}{
		"mode": &r.Mode, "verified": &r.Verified, "scopedTables": &r.ScopedTables,
		"sharedReferenceTables": &r.SharedReferenceTables, "rlsArmed": &r.RLSArmed, "checker": &r.Checker,
	}) || !r.valid() {
		return nil, false
	}
	return &r, true
}

func (r *AkumaTenantScopeReceipt) valid() bool {
	return r != nil && r.Verified && r.ScopedTables >= 0 && r.SharedReferenceTables >= 0 &&
		(r.Mode == "column_ast" || r.Mode == "column_ast_and_rls" || r.Mode == "schema_per_tenant") &&
		r.RLSArmed == (r.Mode == "column_ast_and_rls") && (!r.RLSArmed || r.Checker == "sql_parser_pg+db_txn") &&
		(r.Checker == "sql_parser_pg" || r.Checker == "sql_parser_pg+db_txn" || r.Checker == "sql_parser_mysql")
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
// which must be a JSON object using unique, case-sensitive wire keys,
// returning its raw members.
func decodeAkumaConfirmedDecodeResponse(data []byte, out interface{}) (map[string]json.RawMessage, error) {
	members, ok := akumaUniqueMembers[json.RawMessage](data)
	if !ok {
		return nil, akumaConfirmedDecodeInvalid("confirmed decode response must be an object with unique keys", data)
	}
	if !akumaExactKeys(data, reflect.TypeOf(out)) {
		return nil, akumaConfirmedDecodeInvalid("confirmed decode response keys must be unique and match their exact case", data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return nil, akumaConfirmedDecodeInvalid("decode confirmed decode response: "+err.Error(), data)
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
		(d.SupersededVersion != nil && *d.SupersededVersion < 1) || !akumaValidColumn(&d.Target, summary["target"]) || !akumaValidDigests(&d.Digests) {
		return nil, akumaConfirmedDecodeInvalid("confirmed decode response missing a complete confirmedDecode", data)
	}
	return &resp, nil
}

// SuggestConfirmedDecodes discovers metadata (nil request) or observed codes
// for one column. This call never stages or confirms a meaning.
func (c *AkumaClient) SuggestConfirmedDecodes(ctx context.Context, sourceID string, req *AkumaSuggestConfirmedDecodesRequest) (*AkumaSuggestConfirmedDecodesResponse, error) {
	path, err := akumaConfirmedDecodesPath(sourceID, "/suggest")
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &AkumaSuggestConfirmedDecodesRequest{}
	}
	discover := req.SourceSchema == "" && req.SourceTable == "" && req.SourceColumn == ""
	if !discover && akumaAnyBlank(req.SourceSchema, req.SourceTable, req.SourceColumn) {
		return nil, &KaizenError{Message: "supply all three source identifiers", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.post(ctx, path, req)
	if err != nil {
		return nil, err
	}
	var resp AkumaSuggestConfirmedDecodesResponse
	members, err := decodeAkumaConfirmedDecodeResponse(data, &resp)
	if err != nil || !akumaValidInlineUnicode(data) || !resp.validFor(req, discover, members) {
		return nil, &KaizenError{Message: "invalid confirmed decode suggestion response", Code: "INVALID_RESPONSE"}
	}
	return &resp, nil
}

func (r *AkumaSuggestConfirmedDecodesResponse) validFor(req *AkumaSuggestConfirmedDecodesRequest, discover bool, fields map[string]json.RawMessage) bool {
	if discover {
		if r.Mode != "discover" || len(fields) != 3 || r.LookupCandidates == nil || r.InlineCandidates == nil ||
			len(r.LookupCandidates) > 25 || len(r.InlineCandidates) > 25 {
			return false
		}
		// Validate presence separately so false and zero stay distinct from null.
		for _, key := range []string{"lookupCandidates", "inlineCandidates"} {
			var entries []json.RawMessage
			if json.Unmarshal(fields[key], &entries) != nil {
				return false
			}
			for i, raw := range entries {
				m, ok := akumaUniqueMembers[json.RawMessage](raw)
				if !ok || akumaRawNull(m["alreadyConfirmed"]) {
					return false
				}
				if key == "lookupCandidates" {
					c := r.LookupCandidates[i]
					if akumaAnyBlank(c.SourceSchema, c.SourceTable, c.SourceColumn, c.LookupSchema, c.LookupTable, c.CodeColumn, c.LabelColumn) ||
						(c.Reason != "foreign_key" && c.Reason != "name_match") || (m["scopeColumn"] != nil && akumaAnyBlank(c.ScopeColumn)) {
						return false
					}
				} else {
					c := r.InlineCandidates[i]
					if akumaAnyBlank(c.SourceSchema, c.SourceTable, c.SourceColumn, c.SourceType) ||
						akumaRawNull(m["estimatedDistinct"]) || c.EstimatedDistinct < 0 || c.EstimatedDistinct > 100 {
						return false
					}
				}
			}
		}
		return true
	}
	if r.Mode != "codes" || r.Codes == nil {
		return false
	}
	if r.Status == "refused" {
		return len(fields) == 4 && len(r.Codes) == 0 && !akumaAnyBlank(r.RefusalReason)
	}
	if r.Status != "ok" || len(fields) != 8 || r.SourceSchema != req.SourceSchema || r.SourceTable != req.SourceTable ||
		r.SourceColumn != req.SourceColumn || akumaAnyBlank(r.SourceType) || r.AlreadyConfirmed == nil || len(r.Codes) < 1 || len(r.Codes) > 100 {
		return false
	}
	seen := make(map[string]bool, len(r.Codes))
	for _, code := range r.Codes {
		if akumaAnyBlank(code) || len(code) > 64 || strings.ContainsRune(code, 0) || seen[code] {
			return false
		}
		seen[code] = true
	}
	return true
}

// CheckConfirmedDecode verifies a lookup or inline decode of a source column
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
	valid := (req.Kind == "" || req.Kind == "lookup_table") && req.CodeToMeaning == nil &&
		!akumaAnyBlank(req.SourceSchema, req.SourceTable, req.SourceColumn, req.LookupSchema, req.LookupTable, req.CodeColumn, req.LabelColumn)
	if req.Kind == "inline_dictionary" {
		valid = !akumaAnyBlank(req.SourceSchema, req.SourceTable, req.SourceColumn) &&
			req.LookupSchema == "" && req.LookupTable == "" && req.CodeColumn == "" && req.LabelColumn == "" &&
			req.ScopeColumn == "" && req.CategoryOrScope == nil && akumaValidInlineDictionary(req.CodeToMeaning)
	}
	if !valid {
		return nil, &KaizenError{Message: "invalid confirmed decode request", Code: "INVALID_REQUEST"}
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
		preview, previewOK := akumaDecodeSelection(members["preview"], resp.Target)
		if akumaAnyBlank(resp.VerificationID, resp.ExpiresAt) || resp.ExpectedActiveVersion == nil || *resp.ExpectedActiveVersion < 0 ||
			!akumaValidTarget(resp.Target, members["target"]) || !previewOK || resp.Warnings == nil || resp.Checks == nil || !akumaValidDigests(resp.Digests) {
			return nil, akumaConfirmedDecodeInvalid("confirmed decode DataCompatible response incomplete", data)
		}
		resp.Preview = &preview
	case AkumaConfirmedDecodeVerdictContradicted, AkumaConfirmedDecodeVerdictInconclusive:
		// failedCheck is present but may be empty; target is omitted when
		// unresolved, but a present one (never null) is complete.
		_, hasTarget := members["target"]
		if akumaAnyBlank(resp.Reason) || akumaRawNull(members["failedCheck"]) || resp.Checks == nil ||
			(hasTarget && !akumaValidTarget(resp.Target, members["target"])) {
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
		entryMembers, ok := akumaUniqueMembers[json.RawMessage](entry)
		if ok && !akumaUnmarshalExact(entry, &a) {
			ok = false
		}
		if ok {
			a.Selection, ok = akumaDecodeSelection(entryMembers["selection"], &a.Target)
		}
		if !ok || akumaAnyBlank(a.ID, a.ConfirmedAt) || a.Version < 1 || !akumaValidTarget(&a.Target, entryMembers["target"]) || !akumaValidDigests(&a.Digests) {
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

// CreateSampleSource creates or reopens the owner's read-only Orders Sample source.
func (c *AkumaClient) CreateSampleSource(ctx context.Context) (*AkumaSourceMutationResponse, error) {
	data, err := c.http.post(ctx, "/v1/akuma/sources/sample", map[string]any{})
	if err != nil {
		return nil, err
	}

	var resp AkumaSourceMutationResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("decode akuma sample source response: %w", err)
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

// sourceRequest decodes one owner-scoped response. Deletions require an empty 204.
func (c *AkumaClient) sourceRequest(ctx context.Context, method, sourceID, resource string, body, result any) error {
	path, err := akumaTenantPath(sourceID, resource)
	if err != nil {
		return err
	}
	if method == "DELETE" {
		return c.http.deleteNoContent(ctx, path)
	}
	data, err := c.http.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, result); err != nil {
		return fmt.Errorf("decode Akuma %s: %w", resource, err)
	}
	return nil
}

// ListCuration — List glossary rules.
func (c *AkumaClient) ListCuration(ctx context.Context, sourceID string) (*AkumaCurationResponse, error) {
	var result AkumaCurationResponse
	if err := c.sourceRequest(ctx, "GET", sourceID, "curation", nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UpsertCurationRule — Set a display name or exclusion for a table or column.
func (c *AkumaClient) UpsertCurationRule(ctx context.Context, sourceID string, request *AkumaCurationInput) (*AkumaCurationRule, error) {
	if request == nil {
		return nil, &KaizenError{Message: "request required", Code: "INVALID_REQUEST"}
	}
	var result AkumaCurationRule
	if err := c.sourceRequest(ctx, "PUT", sourceID, "curation", request, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// DeleteCurationRule — Remove a glossary rule.
func (c *AkumaClient) DeleteCurationRule(ctx context.Context, sourceID, ruleID string) error {
	if ruleID == "" || ruleID == "." || ruleID == ".." {
		return &KaizenError{Message: "invalid ruleId", Code: "INVALID_REQUEST"}
	}
	return c.sourceRequest(ctx, "DELETE", sourceID, "curation/"+url.PathEscape(ruleID), nil, nil)
}

// ListSavedQueries — List saved SQL and current verification status.
func (c *AkumaClient) ListSavedQueries(ctx context.Context, sourceID string) (*AkumaSavedQueriesResponse, error) {
	var result AkumaSavedQueriesResponse
	if err := c.sourceRequest(ctx, "GET", sourceID, "saved-queries", nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// CreateSavedQuery — Save a read-only SQL draft.
func (c *AkumaClient) CreateSavedQuery(ctx context.Context, sourceID string, request *AkumaCreateSavedQueryRequest) (*AkumaSavedQuery, error) {
	if request == nil {
		return nil, &KaizenError{Message: "request required", Code: "INVALID_REQUEST"}
	}
	var result AkumaSavedQuery
	if err := c.sourceRequest(ctx, "POST", sourceID, "saved-queries", request, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UpdateSavedQuery — Edit a saved query. Changing SQL clears verification.
func (c *AkumaClient) UpdateSavedQuery(ctx context.Context, sourceID, queryID string, request *AkumaUpdateSavedQueryRequest) (*AkumaSavedQuery, error) {
	if queryID == "" || queryID == "." || queryID == ".." {
		return nil, &KaizenError{Message: "invalid queryId", Code: "INVALID_REQUEST"}
	}
	if request == nil {
		return nil, &KaizenError{Message: "request required", Code: "INVALID_REQUEST"}
	}
	var result AkumaSavedQuery
	if err := c.sourceRequest(ctx, "PATCH", sourceID, "saved-queries/"+url.PathEscape(queryID), request, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// DeleteSavedQuery — Delete a saved query and its alerts.
func (c *AkumaClient) DeleteSavedQuery(ctx context.Context, sourceID, queryID string) error {
	if queryID == "" || queryID == "." || queryID == ".." {
		return &KaizenError{Message: "invalid queryId", Code: "INVALID_REQUEST"}
	}
	return c.sourceRequest(ctx, "DELETE", sourceID, "saved-queries/"+url.PathEscape(queryID), nil, nil)
}

// VerifySavedQuery — Verify SQL against the current source and exclusions.
func (c *AkumaClient) VerifySavedQuery(ctx context.Context, sourceID, queryID string, request *AkumaVerifySavedQueryRequest) (*AkumaSavedQuery, error) {
	if queryID == "" || queryID == "." || queryID == ".." {
		return nil, &KaizenError{Message: "invalid queryId", Code: "INVALID_REQUEST"}
	}
	if request == nil {
		request = &AkumaVerifySavedQueryRequest{}
	}
	var result AkumaSavedQuery
	if err := c.sourceRequest(ctx, "POST", sourceID, "saved-queries/"+url.PathEscape(queryID)+"/verify", request, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UnverifySavedQuery — Clear verification and pause active alerts.
func (c *AkumaClient) UnverifySavedQuery(ctx context.Context, sourceID, queryID string) (*AkumaSavedQuery, error) {
	if queryID == "" || queryID == "." || queryID == ".." {
		return nil, &KaizenError{Message: "invalid queryId", Code: "INVALID_REQUEST"}
	}
	var result AkumaSavedQuery
	if err := c.sourceRequest(ctx, "POST", sourceID, "saved-queries/"+url.PathEscape(queryID)+"/unverify", nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// RunSavedQuery — Execute stored SQL without model generation.
func (c *AkumaClient) RunSavedQuery(ctx context.Context, sourceID, queryID string, request *AkumaRunSavedQueryRequest) (*AkumaSavedQueryRun, error) {
	if queryID == "" || queryID == "." || queryID == ".." {
		return nil, &KaizenError{Message: "invalid queryId", Code: "INVALID_REQUEST"}
	}
	if request == nil {
		request = &AkumaRunSavedQueryRequest{}
	}
	var result AkumaSavedQueryRun
	if err := c.sourceRequest(ctx, "POST", sourceID, "saved-queries/"+url.PathEscape(queryID)+"/run", request, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// ListAlerts — List scheduled alerts.
func (c *AkumaClient) ListAlerts(ctx context.Context, sourceID string) (*AkumaAlertsResponse, error) {
	var result AkumaAlertsResponse
	if err := c.sourceRequest(ctx, "GET", sourceID, "alerts", nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// CreateAlert — Schedule a verified query or active metric.
func (c *AkumaClient) CreateAlert(ctx context.Context, sourceID string, request *AkumaCreateAlertRequest) (*AkumaAlertRule, error) {
	if request == nil {
		return nil, &KaizenError{Message: "request required", Code: "INVALID_REQUEST"}
	}
	var result AkumaAlertRule
	if err := c.sourceRequest(ctx, "POST", sourceID, "alerts", request, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UpdateAlert — Pause or resume a scheduled alert.
func (c *AkumaClient) UpdateAlert(ctx context.Context, sourceID, alertID string, request *AkumaUpdateAlertRequest) (*AkumaAlertRule, error) {
	if alertID == "" || alertID == "." || alertID == ".." {
		return nil, &KaizenError{Message: "invalid alertId", Code: "INVALID_REQUEST"}
	}
	if request == nil {
		return nil, &KaizenError{Message: "request required", Code: "INVALID_REQUEST"}
	}
	var result AkumaAlertRule
	if err := c.sourceRequest(ctx, "PATCH", sourceID, "alerts/"+url.PathEscape(alertID), request, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// DeleteAlert — Delete a scheduled alert and its history.
func (c *AkumaClient) DeleteAlert(ctx context.Context, sourceID, alertID string) error {
	if alertID == "" || alertID == "." || alertID == ".." {
		return &KaizenError{Message: "invalid alertId", Code: "INVALID_REQUEST"}
	}
	return c.sourceRequest(ctx, "DELETE", sourceID, "alerts/"+url.PathEscape(alertID), nil, nil)
}

// ListAlertEvents — List the 50 most recent evaluations and delivery outcomes.
func (c *AkumaClient) ListAlertEvents(ctx context.Context, sourceID, alertID string) (*AkumaAlertEventsResponse, error) {
	if alertID == "" || alertID == "." || alertID == ".." {
		return nil, &KaizenError{Message: "invalid alertId", Code: "INVALID_REQUEST"}
	}
	var result AkumaAlertEventsResponse
	if err := c.sourceRequest(ctx, "GET", sourceID, "alerts/"+url.PathEscape(alertID)+"/events", nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// EvaluateAlert — Evaluate an active rule now.
func (c *AkumaClient) EvaluateAlert(ctx context.Context, sourceID, alertID string, request *AkumaEvaluateAlertRequest) (*AkumaAlertEvent, error) {
	if alertID == "" || alertID == "." || alertID == ".." {
		return nil, &KaizenError{Message: "invalid alertId", Code: "INVALID_REQUEST"}
	}
	if request == nil {
		request = &AkumaEvaluateAlertRequest{}
	}
	var result AkumaAlertEvent
	if err := c.sourceRequest(ctx, "POST", sourceID, "alerts/"+url.PathEscape(alertID)+"/evaluate", request, &result); err != nil {
		return nil, err
	}
	return &result, nil
}
