package kaizen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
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
		copy.Execution = nil
		copy.Receipts = ""
		copy.Clarifications = ""
		copy.ClarificationReply = nil
		copy.FollowUp = nil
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
// Answer a needs_clarification response with ConsumeClarification or, when its
// Kind is AkumaClarificationKindTenantStateless, by sending the request that
// AnswerClarification builds.
func (c *AkumaClient) QueryInteractive(ctx context.Context, req *AkumaInteractiveQueryRequest) (*AkumaInteractiveQueryResponse, error) {
	data, err := c.http.post(ctx, "/v1/akuma/queries/interactive", req)
	if err != nil {
		return nil, err
	}
	return parseAkumaInteractiveResponse(data)
}

// VerifyTenantSQL proves SQL that you already have for the tenant of the client's
// token, which must have been minted with AllowSQLVerify. A proven statement
// comes back completed, as a query reply does. ExecuteVerifiedResult runs it, and
// ExecuteVerifiedStream does when RowBound.Cap is above 1,000. A
// refused one comes back abstained with a Code. A completed reply that is not for
// this request is an INVALID_RESPONSE. Verification is not permission to run SQL
// that an end user wrote.
func (c *AkumaClient) VerifyTenantSQL(ctx context.Context, req *AkumaVerifyTenantSQLRequest) (*AkumaInteractiveQueryResponse, error) {
	if req == nil || akumaAnyBlank(req.SQL, string(req.Dialect)) || req.MaxRows < 0 || req.Rebound != nil && !strings.HasPrefix(req.Rebound.Receipt, receiptPrefix) {
		return nil, &KaizenError{Message: "invalid tenant SQL verification request", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.post(ctx, "/v1/akuma/queries/verify", req)
	if err != nil {
		return nil, err
	}
	return req.parseReply(data)
}

// parseReply parses the reply to this request and refuses a completed one that is
// not for it.
func (req *AkumaVerifyTenantSQLRequest) parseReply(data []byte) (*AkumaInteractiveQueryResponse, error) {
	reply, err := parseAkumaInteractiveResponse(data)
	if err != nil {
		return nil, err
	}
	if reply.Status == AkumaInteractiveQueryStatusCompleted && !req.provenBy(reply) {
		return nil, &KaizenError{Message: "completed verification does not match the request", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	return reply, nil
}

// limitCount is all that may follow the LIMIT that a re-bound replaces.
var limitCount = regexp.MustCompile(`\A[1-9][0-9]*\z`)

// provenBy reports whether a completed reply proves the SQL of this request on
// its terms. The parser has checked each member and that they match each other.
func (req *AkumaVerifyTenantSQLRequest) provenBy(reply *AkumaInteractiveQueryResponse) bool {
	bound := reply.RowBound
	if reply.Result == nil || reply.TenantScope == nil || bound == nil || reply.ScopeSummary == nil {
		return false
	}
	checker := tenantScopeCheckers[reply.TenantScope.Checker]
	// A verification runs nothing, so no transaction can be behind its proof. A
	// time zone needs the caller's word that the SQL will run in it.
	if checker.dbTxn || checker.sessionTZ && (req.Execution == nil || !req.Execution.SessionTimezone) {
		return false
	}
	dialect := "postgres"
	if checker.mysql {
		dialect = "mysql"
	}
	probe := req.Execution != nil && req.Execution.RowProbe
	rowCap := req.MaxRows
	if rowCap == 0 || rowCap > akumaDefaultRowCap && !probe {
		rowCap = akumaDefaultRowCap
	}
	source, proven := "saved", reply.Result.SQL == req.SQL
	if req.Rebound != nil {
		// Only the number after the last LIMIT may change, to the reply's own.
		at := strings.LastIndex(req.SQL, " LIMIT ")
		source, proven = "injected", at >= 0 && limitCount.MatchString(req.SQL[at+len(" LIMIT "):]) &&
			reply.Result.SQL == fmt.Sprintf("%s LIMIT %d", req.SQL[:at], bound.SQLLimit)
	}
	return proven && strings.EqualFold(string(req.Dialect), dialect) &&
		bound.Source == source && bound.Rebound == (req.Rebound != nil) && bound.Cap == rowCap && bound.ProbeRequested == probe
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
	if isStatelessToken(req.ClarificationToken) {
		return nil, invalidTurn("this clarification is stateless: answer it with AnswerClarification and QueryInteractive")
	}
	if strings.TrimSpace(req.OptionID) == "" {
		return nil, &KaizenError{Message: "optionId is required", Code: "INVALID_REQUEST"}
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return nil, &KaizenError{Message: "IdempotencyKey is required for consume", Code: "INVALID_REQUEST"}
	}
	headers := map[string]string{"Idempotency-Key": req.IdempotencyKey}
	data, err := c.http.requestWithHeaders(ctx, "POST", "/v1/akuma/queries/interactive", req, headers)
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
	validBound := true
	if raw, exists := rawEnvelope["rowBound"]; exists {
		resp.RowBound, validBound = akumaDecodeRowBound(raw)
		validBound = validBound && resp.TenantScope != nil
	}
	if !validBound || resp.TenantScope != nil && !resp.RowBound.matches(tenantScopeCheckers[resp.TenantScope.Checker]) {
		return nil, &KaizenError{Message: "invalid interactive rowBound", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	if status == AkumaInteractiveQueryStatusCompleted && (resp.Code == "tenant_scope_unproven" || resp.Code == "row_bound_unproven") {
		return nil, &KaizenError{Message: "completed query cannot have an unproven code", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	if status == AkumaInteractiveQueryStatusCompleted && resp.Code == "reporting_contract_unproven" {
		return nil, &KaizenError{Message: "completed query cannot have an unproven reporting contract", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	if status == AkumaInteractiveQueryStatusCompleted && resp.Code == AkumaCodeJoinFanoutUnproven {
		return nil, &KaizenError{Message: "completed query cannot have unproven totals", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	if !akumaDecodePresent(rawEnvelope, map[string]interface{}{"reporting": &resp.Reporting, "columnMetadata": &resp.ColumnMetadata}) || !resp.validReporting() {
		return nil, &KaizenError{Message: "invalid interactive reporting or columnMetadata", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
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
		if !resp.Clarification.validStatelessForm() {
			return nil, &KaizenError{Message: "invalid stateless clarification", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
		}
	}
	if err := resp.parseReceipt(data); err != nil {
		return nil, err
	}
	return &resp, nil
}

// parseReceipt reads the two members that describe the proven SQL. The rest of
// the envelope has been parsed.
func (r *AkumaInteractiveQueryResponse) parseReceipt(data []byte) error {
	if raw, exists := r.RawResponse["scopeSummary"]; exists {
		summary, ok := akumaDecodeScopeSummary(raw)
		if !ok || r.TenantScope == nil {
			return &KaizenError{Message: "invalid interactive scopeSummary", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
		}
		r.ScopeSummary = summary
	}
	if raw, exists := r.RawResponse["receipt"]; exists {
		if json.Unmarshal(raw, &r.Receipt) != nil || r.TenantScope == nil ||
			!validReceipt(r.Receipt, r.Result.SQL, r.TenantScope, r.RowBound, r.Reporting) {
			return &KaizenError{Message: "invalid interactive receipt", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
		}
	}
	return nil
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
	if !akumaPathID(sourceID) {
		return "", &KaizenError{Message: "invalid sourceID", Code: "INVALID_REQUEST"}
	}
	return "/v1/akuma/sources/" + url.PathEscape(sourceID) + "/" + resource, nil
}

// akumaPathID reports whether an ID can only be one segment of a path.
func akumaPathID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "/?#") && strings.IndexFunc(id, unicode.IsSpace) < 0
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
	if p.TableScopes != nil && (!validAkumaTableScopes(*p.TableScopes) || p.Mode != "column_scope" && len(*p.TableScopes) != 0) {
		return false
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

// validAkumaTableScopes checks the shape of the scopes. A nil map is refused: it
// is neither "leave the member out" nor "remove the scopes".
func validAkumaTableScopes(scopes map[string]AkumaTableScope) bool {
	if scopes == nil || len(scopes) > 100 {
		return false
	}
	for table, scope := range scopes {
		if akumaAnyBlank(table) || (scope.TenantColumn == "") == (scope.Via == nil) || scope.TenantColumn != "" && akumaAnyBlank(scope.TenantColumn) ||
			scope.Via != nil && akumaAnyBlank(scope.Via.Column, scope.Via.Parent, scope.Via.ParentKey) {
			return false
		}
	}
	return true
}

// akumaDecodeTenantPolicyInput reads the writable fields of a policy that the
// API returned.
func akumaDecodeTenantPolicyInput(raw json.RawMessage, policy *AkumaTenantPolicyInput) bool {
	return akumaDecodePolicyFields(raw, policy) && policy.valid()
}

// akumaDecodePolicyFields reads a policy that can break the rules, as a draft's
// can. The shape of its tableScopes is checked all the same. It keeps the
// difference between no tableScopes and {}.
func akumaDecodePolicyFields(raw json.RawMessage, policy *AkumaTenantPolicyInput) bool {
	members, ok := akumaRawMembers(raw)
	// A JSON null has a non-nil RawMessage, unlike an omitted policy field.
	if !ok || members["tenantColumn"] == nil || members["tenantValueType"] == nil ||
		members["rlsSessionSetting"] == nil || members["tenantSchemaPrefix"] == nil || !akumaUnmarshalExact(raw, policy) ||
		policy.AllowedTables == nil || policy.SharedReferenceTables == nil || policy.SharedReferenceSchemas == nil {
		return false
	}
	if scopes, present := members["tableScopes"]; present {
		entries, ok := akumaRawMembers(scopes)
		if !ok || !validAkumaTableScopes(*policy.TableScopes) {
			return false
		}
		for _, entry := range entries {
			// Exactly one of the two members, and a null one is there, too.
			scope, _ := akumaRawMembers(entry)
			if (scope["tenantColumn"] == nil) == (scope["via"] == nil) || !akumaExactKeys(entry, reflect.TypeOf(AkumaTableScope{})) {
				return false
			}
		}
	}
	return true
}

func akumaDecodeTenantPolicyWarning(entry json.RawMessage) (warning AkumaTenantPolicyWarning, ok bool) {
	return warning, !akumaRawNull(entry) && akumaUnmarshalExact(entry, &warning) && !akumaAnyBlank(warning.Code)
}

func akumaDecodeTableResolution(entry json.RawMessage) (resolution AkumaTableResolution, ok bool) {
	members, ok := akumaRawMembers(entry)
	return resolution, ok && !akumaRawNull(members["depth"]) && akumaUnmarshalExact(entry, &resolution) &&
		!akumaAnyBlank(resolution.Table, resolution.Kind) && resolution.Depth >= 0 && resolution.Evidence != nil
}

func parseAkumaTenantPolicy(data []byte) (*AkumaSourceTenantPolicy, error) {
	var policy AkumaSourceTenantPolicy
	members, ok := akumaRawMembers(data)
	warnings, warningsOK := akumaDecodeArray(members["warnings"], akumaDecodeTenantPolicyWarning)
	policy.Warnings = warnings
	if !ok || !warningsOK || members["warnings"] != nil && warnings == nil || !akumaDecodeTenantPolicyInput(data, &policy.AkumaTenantPolicyInput) ||
		!akumaDecodeExact(members, map[string]interface{}{
			"sourceId": &policy.SourceID, "policyRevision": &policy.PolicyRevision,
			"createdAt": &policy.CreatedAt, "updatedAt": &policy.UpdatedAt,
		}) || policy.PolicyRevision < 1 || akumaAnyBlank(policy.SourceID, policy.CreatedAt, policy.UpdatedAt) {
		return nil, &KaizenError{Message: "invalid tenant policy response", Code: "INVALID_RESPONSE"}
	}
	return &policy, nil
}

func parseAkumaReportingContract(data []byte) (*AkumaSourceReportingContract, error) {
	var view AkumaSourceReportingContract
	members, ok := akumaRawMembers(data)
	if !ok || !akumaDecodeExact(members, map[string]interface{}{
		"sourceId": &view.SourceID, "dialect": &view.Dialect, "formatVersion": &view.FormatVersion,
		"contractRevision": &view.ContractRevision, "contractHash": &view.ContractHash, "warnings": &view.Warnings,
		"createdAt": &view.CreatedAt, "updatedAt": &view.UpdatedAt,
	}) || !akumaDecodeContract(members["contract"], &view.Contract) || !akumaDecodePresent(members, map[string]interface{}{"unchanged": &view.Unchanged}) ||
		akumaAnyBlank(view.SourceID, view.CreatedAt, view.UpdatedAt) || view.Dialect != "postgres" && view.Dialect != "mysql" ||
		view.FormatVersion != 1 || view.ContractRevision < 1 || !akumaContractHash.MatchString(view.ContractHash) {
		return nil, &KaizenError{Message: "invalid reporting contract response", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	return &view, nil
}

func akumaDecodeContract(raw json.RawMessage, contract *AkumaReportingContract) bool {
	return !akumaRawNull(raw) && akumaUnmarshalExact(raw, contract) && contract.Version == 1 && contract.Tables != nil
}

func (c *AkumaClient) reportingContractRequest(ctx context.Context, method, sourceID, resource string, body interface{}) ([]byte, error) {
	path, err := akumaTenantPath(sourceID, resource)
	if err != nil {
		return nil, err
	}
	return c.http.request(ctx, method, path, body)
}

// GetReportingContract reads the source's reporting contract with an owner's
// key. A source without one returns a KaizenError with status 404.
func (c *AkumaClient) GetReportingContract(ctx context.Context, sourceID string) (*AkumaSourceReportingContract, error) {
	data, err := c.reportingContractRequest(ctx, "GET", sourceID, "reporting-contract", nil)
	if err != nil {
		return nil, err
	}
	return parseAkumaReportingContract(data)
}

// SetReportingContract stores a contract, which every later tenant answer of the
// source must satisfy. The problems of an invalid one are in KaizenError.Data.
func (c *AkumaClient) SetReportingContract(ctx context.Context, sourceID string, contract *AkumaReportingContract, opts *AkumaSetReportingContractOptions) (*AkumaSourceReportingContract, error) {
	if contract == nil || opts != nil && opts.ExpectedRevision != nil && *opts.ExpectedRevision < 0 {
		return nil, &KaizenError{Message: "invalid reporting contract request", Code: "INVALID_REQUEST"}
	}
	body := struct {
		Contract         *AkumaReportingContract `json:"contract"`
		ExpectedRevision *int64                  `json:"expectedRevision,omitempty"`
	}{Contract: contract}
	if opts != nil {
		body.ExpectedRevision = opts.ExpectedRevision
	}
	data, err := c.reportingContractRequest(ctx, "PUT", sourceID, "reporting-contract", body)
	if err != nil {
		return nil, err
	}
	return parseAkumaReportingContract(data)
}

// DeleteReportingContract removes the contract and returns nil on HTTP 204.
// Later tenant answers are not checked against one.
func (c *AkumaClient) DeleteReportingContract(ctx context.Context, sourceID string) error {
	path, err := akumaTenantPath(sourceID, "reporting-contract")
	if err != nil {
		return err
	}
	return c.http.deleteNoContent(ctx, path)
}

// ValidateReportingContract checks a contract against the source's schema and
// tenant policy, and stores nothing.
func (c *AkumaClient) ValidateReportingContract(ctx context.Context, sourceID string, contract *AkumaReportingContract) (*AkumaReportingContractValidation, error) {
	if contract == nil {
		return nil, &KaizenError{Message: "invalid reporting contract request", Code: "INVALID_REQUEST"}
	}
	data, err := c.reportingContractRequest(ctx, "POST", sourceID, "reporting-contract/validate", map[string]interface{}{"contract": contract})
	if err != nil {
		return nil, err
	}
	var result AkumaReportingContractValidation
	members, ok := akumaRawMembers(data)
	if !ok || !akumaDecodeExact(members, map[string]interface{}{
		"valid": &result.Valid, "contractHash": &result.ContractHash, "warnings": &result.Warnings,
	}) || !akumaDecodeContract(members["contract"], &result.Contract) || !result.Valid || !akumaContractHash.MatchString(result.ContractHash) {
		return nil, &KaizenError{Message: "invalid reporting contract validation response", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	return &result, nil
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
	return c.UpsertTenantPolicyWithOptions(ctx, sourceID, policy, nil)
}

// UpsertTenantPolicyWithOptions replaces the policy only when the stored one is the
// revision that was read. Otherwise it returns HTTP 409 with the code
// "tenant_policy_conflict" and changes nothing: read the policy again. A server
// without this check returns HTTP 400. Do not send the policy again without it.
func (c *AkumaClient) UpsertTenantPolicyWithOptions(ctx context.Context, sourceID string, policy *AkumaTenantPolicyInput, opts *TenantPolicyUpsertOptions) (*AkumaSourceTenantPolicy, error) {
	path, err := akumaTenantPath(sourceID, "tenant-policy")
	if err != nil {
		return nil, err
	}
	if policy == nil || !policy.valid() || opts != nil && opts.ExpectedRevision != nil && *opts.ExpectedRevision < 0 {
		return nil, &KaizenError{Message: "invalid tenant policy", Code: "INVALID_REQUEST"}
	}
	body := struct {
		*AkumaTenantPolicyInput
		ExpectedRevision *int64 `json:"expectedRevision,omitempty"`
	}{AkumaTenantPolicyInput: policy}
	if opts != nil {
		body.ExpectedRevision = opts.ExpectedRevision
	}
	data, err := c.http.request(ctx, "PUT", path, body)
	if err != nil {
		return nil, err
	}
	return parseAkumaTenantPolicy(data)
}

// ValidateTenantPolicy checks a policy as UpsertTenantPolicy would and stores
// nothing, so tokens stay valid. The problems of an invalid policy with
// TableScopes are in KaizenError.Data.
func (c *AkumaClient) ValidateTenantPolicy(ctx context.Context, sourceID string, policy *AkumaTenantPolicyInput) (*AkumaTenantPolicyValidation, error) {
	path, err := akumaTenantPath(sourceID, "tenant-policy/validate")
	if err != nil {
		return nil, err
	}
	if policy == nil || !policy.valid() {
		return nil, &KaizenError{Message: "invalid tenant policy", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.request(ctx, "POST", path, policy)
	if err != nil {
		return nil, err
	}
	var result AkumaTenantPolicyValidation
	members, _ := akumaRawMembers(data)
	resolution, resolutionOK := akumaDecodeArray(members["resolution"], akumaDecodeTableResolution)
	warnings, warningsOK := akumaDecodeArray(members["warnings"], akumaDecodeTenantPolicyWarning)
	result.Resolution, result.Warnings = resolution, warnings
	if !akumaDecodeExact(members, map[string]interface{}{"valid": &result.Valid}) || !result.Valid ||
		!akumaDecodeTenantPolicyInput(members["policy"], &result.Policy) || !resolutionOK || resolution == nil || !warningsOK || warnings == nil {
		return nil, &KaizenError{Message: "invalid tenant policy validation response", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	return &result, nil
}

// DeleteTenantPolicy removes the policy and returns nil on HTTP 204.
func (c *AkumaClient) DeleteTenantPolicy(ctx context.Context, sourceID string) error {
	path, err := akumaTenantPath(sourceID, "tenant-policy")
	if err != nil {
		return err
	}
	return c.http.deleteNoContent(ctx, path)
}

// akumaDecodeNullable decodes members that must be present and can be null. Each
// destination is a pointer to a pointer.
func akumaDecodeNullable(members map[string]json.RawMessage, fields map[string]interface{}) bool {
	for key, dst := range fields {
		if raw, present := members[key]; !present || json.Unmarshal(raw, dst) != nil {
			return false
		}
	}
	return true
}

func akumaDecodePolicyVersion(raw json.RawMessage) (version AkumaTenantPolicyVersion, ok bool) {
	members, ok := akumaRawMembers(raw)
	contract, contractOK := akumaRawMembers(members["reportingContract"])
	if !ok || !contractOK || !akumaDecodeExact(members, map[string]interface{}{
		"policyRevision": &version.PolicyRevision, "event": &version.Event, "provenance": &version.Provenance,
		"recordedAt": &version.RecordedAt, "live": &version.Live,
	}) || !akumaDecodeNullable(members, map[string]interface{}{
		"restoredFromRevision": &version.RestoredFromRevision, "policyDigest": &version.PolicyDigest,
	}) || !akumaDecodeExact(contract, map[string]interface{}{"state": &version.ReportingContract.State}) ||
		!akumaDecodeNullable(contract, map[string]interface{}{"revision": &version.ReportingContract.Revision, "hash": &version.ReportingContract.Hash}) ||
		version.PolicyRevision < 1 || akumaAnyBlank(version.Event, version.Provenance, version.RecordedAt, version.ReportingContract.State) ||
		(version.PolicyDigest == nil) != (version.Event == "deleted") || version.PolicyDigest != nil && !akumaContractHash.MatchString(*version.PolicyDigest) {
		return version, false
	}
	if policy, present := members["policy"]; present {
		version.Policy = &AkumaTenantPolicyInput{}
		return version, akumaDecodeTenantPolicyInput(policy, version.Policy)
	}
	return version, true
}

// ListTenantPolicyVersions lists the policies that were live, the newest first.
// Pass nil for the first page.
func (c *AkumaClient) ListTenantPolicyVersions(ctx context.Context, sourceID string, opts *AkumaListTenantPolicyVersionsOptions) (*AkumaTenantPolicyVersionList, error) {
	path, err := akumaTenantPath(sourceID, "tenant-policy/versions")
	if err != nil {
		return nil, err
	}
	params := url.Values{}
	if opts != nil {
		if opts.Limit != nil && (*opts.Limit < 1 || *opts.Limit > 100) || opts.Before != nil && *opts.Before < 1 {
			return nil, &KaizenError{Message: "invalid tenant policy versions page", Code: "INVALID_REQUEST"}
		}
		if opts.Limit != nil {
			params.Set("limit", strconv.Itoa(*opts.Limit))
		}
		if opts.Before != nil {
			params.Set("before", strconv.FormatInt(*opts.Before, 10))
		}
	}
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	data, err := c.http.get(ctx, path)
	if err != nil {
		return nil, err
	}
	var page AkumaTenantPolicyVersionList
	members, _ := akumaRawMembers(data)
	versions, ok := akumaDecodeArray(members["versions"], akumaDecodePolicyVersion)
	if page.Versions = versions; !ok || versions == nil || !akumaDecodePresent(members, map[string]interface{}{"nextBefore": &page.NextBefore}) ||
		page.NextBefore != nil && *page.NextBefore < 1 {
		return nil, &KaizenError{Message: "invalid tenant policy versions response", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	return &page, nil
}

func akumaPolicyVersionPath(sourceID string, revision int64, suffix string) (string, error) {
	path, err := akumaTenantPath(sourceID, "tenant-policy/versions/"+strconv.FormatInt(revision, 10)+suffix)
	if err == nil && revision < 1 {
		return "", &KaizenError{Message: "invalid tenant policy revision", Code: "INVALID_REQUEST"}
	}
	return path, err
}

// GetTenantPolicyVersion reads one version with its policy.
func (c *AkumaClient) GetTenantPolicyVersion(ctx context.Context, sourceID string, revision int64) (*AkumaTenantPolicyVersion, error) {
	path, err := akumaPolicyVersionPath(sourceID, revision, "")
	if err != nil {
		return nil, err
	}
	data, err := c.http.get(ctx, path)
	if err != nil {
		return nil, err
	}
	version, ok := akumaDecodePolicyVersion(data)
	if !ok || version.PolicyRevision != revision || (version.Policy == nil) != (version.Event == "deleted") {
		return nil, &KaizenError{Message: "invalid tenant policy version response", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	return &version, nil
}

func akumaPolicyDiffSide(value string) bool {
	revision, err := strconv.ParseInt(value, 10, 64)
	return value == "live" || value == "draft" || err == nil && revision >= 1 && strconv.FormatInt(revision, 10) == value
}

func akumaDecodePolicyChange(raw json.RawMessage) (change AkumaPolicyChange, ok bool) {
	members, ok := akumaRawMembers(raw)
	change.From, change.To = members["from"], members["to"]
	return change, ok && akumaDecodeExact(members, map[string]interface{}{"path": &change.Path, "op": &change.Op}) &&
		(change.Op == "add" || change.Op == "remove" || change.Op == "replace") &&
		(change.From == nil) == (change.Op == "add") && (change.To == nil) == (change.Op == "remove")
}

// DiffTenantPolicyVersions lists what changes from one policy to the other. Each of
// them is a policy revision, "live" or "draft".
func (c *AkumaClient) DiffTenantPolicyVersions(ctx context.Context, sourceID, from, to string) (*AkumaPolicyDiff, error) {
	path, err := akumaTenantPath(sourceID, "tenant-policy/versions/diff")
	if err != nil {
		return nil, err
	}
	if !akumaPolicyDiffSide(from) || !akumaPolicyDiffSide(to) {
		return nil, &KaizenError{Message: "invalid tenant policy versions to compare", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.get(ctx, path+"?"+url.Values{"from": {from}, "to": {to}}.Encode())
	if err != nil {
		return nil, err
	}
	var diff AkumaPolicyDiff
	members, _ := akumaRawMembers(data)
	changes, ok := akumaDecodeArray(members["changes"], akumaDecodePolicyChange)
	if diff.Changes = changes; !ok || changes == nil || !akumaDecodeExact(members, map[string]interface{}{"from": &diff.From, "to": &diff.To}) ||
		diff.From != from || diff.To != to {
		return nil, &KaizenError{Message: "invalid tenant policy diff response", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	return &diff, nil
}

func (r *AkumaPolicyReview) valid() bool {
	return r == nil || akumaContractHash.MatchString(r.PolicyDigest) && akumaContractHash.MatchString(r.SchemaDigest) &&
		(r.ContractHash == nil || akumaContractHash.MatchString(*r.ContractHash))
}

func akumaDecodeContractIdentity(members map[string]json.RawMessage, key string, identity **AkumaContractIdentity) bool {
	raw, present := members[key]
	if !present || string(bytes.TrimSpace(raw)) == "null" {
		return present
	}
	var value AkumaContractIdentity
	fields, ok := akumaRawMembers(raw)
	*identity = &value
	return ok && akumaDecodeExact(fields, map[string]interface{}{"revision": &value.Revision, "hash": &value.Hash}) &&
		value.Revision >= 1 && akumaContractHash.MatchString(value.Hash)
}

// parseAkumaWrittenPolicy reads what a restore and an activation have in common.
func parseAkumaWrittenPolicy(data []byte, contractKey string, contract **AkumaContractIdentity, tokensInvalidated *bool) (*AkumaSourceTenantPolicy, map[string]json.RawMessage, error) {
	policy, err := parseAkumaTenantPolicy(data)
	members, _ := akumaRawMembers(data)
	if err != nil || policy.Warnings == nil || !akumaDecodeExact(members, map[string]interface{}{"tokensInvalidated": tokensInvalidated}) || !*tokensInvalidated ||
		!akumaDecodeContractIdentity(members, contractKey, contract) {
		return nil, nil, &KaizenError{Message: "invalid tenant policy response", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	return policy, members, nil
}

// RestoreTenantPolicyVersion makes the policy of an earlier version the live one.
// It is stored as a new revision, so every earlier tenant token becomes invalid.
// The reporting contract stays as it is. When a revision in req is not the live
// one, it returns HTTP 409 and changes nothing: read both again.
func (c *AkumaClient) RestoreTenantPolicyVersion(ctx context.Context, sourceID string, revision int64, req *AkumaRestoreTenantPolicyRequest) (*AkumaRestoredTenantPolicy, error) {
	path, err := akumaPolicyVersionPath(sourceID, revision, "/restore")
	if err != nil {
		return nil, err
	}
	if req == nil || req.ExpectedPolicyRevision < 0 || req.ExpectedContractRevision < 0 || !req.Reviewed.valid() {
		return nil, &KaizenError{Message: "invalid tenant policy restore request", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.post(ctx, path, req)
	if err != nil {
		return nil, err
	}
	var restored AkumaRestoredTenantPolicy
	policy, members, err := parseAkumaWrittenPolicy(data, "contractKept", &restored.ContractKept, &restored.TokensInvalidated)
	if err != nil {
		return nil, err
	}
	if !akumaDecodeExact(members, map[string]interface{}{"restoredFromRevision": &restored.RestoredFromRevision}) || restored.RestoredFromRevision != revision {
		return nil, &KaizenError{Message: "invalid tenant policy restore response", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	restored.AkumaSourceTenantPolicy = *policy
	return &restored, nil
}

func akumaDecodePolicyProblem(raw json.RawMessage) (problem AkumaPolicyProblem, ok bool) {
	members, ok := akumaRawMembers(raw)
	return problem, ok && akumaDecodeExact(members, map[string]interface{}{"path": &problem.Path, "code": &problem.Code}) &&
		akumaDecodePresent(members, map[string]interface{}{"detail": &problem.Detail}) && !akumaAnyBlank(problem.Code)
}

func parseAkumaTenantPolicyDraft(data []byte) (*AkumaTenantPolicyDraft, error) {
	var draft AkumaTenantPolicyDraft
	contract := &draft.ReportingContract
	members, _ := akumaRawMembers(data)
	proposed, _ := akumaRawMembers(members["reportingContract"])
	policy, _ := akumaRawMembers(members["policy"])
	problems, problemsOK := akumaDecodeArray(members["problems"], akumaDecodePolicyProblem)
	warnings, warningsOK := akumaDecodeArray(members["warnings"], akumaDecodeTenantPolicyWarning)
	draft.Problems, draft.Warnings = problems, warnings
	ok := akumaDecodeExact(members, map[string]interface{}{
		"draftId": &draft.DraftID, "draftVersion": &draft.DraftVersion, "draftDigest": &draft.DraftDigest, "valid": &draft.Valid, "updatedAt": &draft.UpdatedAt,
	}) && akumaDecodeNullable(members, map[string]interface{}{
		"basePolicyRevision": &draft.BasePolicyRevision, "baseContractRevision": &draft.BaseContractRevision,
	}) && !akumaRawNull(policy["mode"]) && akumaDecodePolicyFields(members["policy"], &draft.Policy) &&
		akumaDecodeExact(proposed, map[string]interface{}{"disposition": &contract.Disposition, "warnings": &contract.Warnings}) &&
		akumaDecodePresent(proposed, map[string]interface{}{"contractHash": &contract.ContractHash}) &&
		problemsOK && problems != nil && warningsOK && warnings != nil &&
		draft.DraftVersion >= 1 && !akumaAnyBlank(draft.DraftID, draft.UpdatedAt) && akumaContractHash.MatchString(draft.DraftDigest)
	switch contract.Disposition {
	case "replace":
		contract.Contract = &AkumaReportingContract{}
		ok = ok && akumaDecodeContract(proposed["contract"], contract.Contract) && akumaContractHash.MatchString(contract.ContractHash)
	case "keep", "remove":
		ok = ok && proposed["contract"] == nil && proposed["contractHash"] == nil
	default:
		ok = false
	}
	if !ok {
		return nil, &KaizenError{Message: "invalid tenant policy draft response", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	return &draft, nil
}

// GetTenantPolicyDraft reads the source's draft, and checks it against what is live
// now. A source without a draft returns a KaizenError with status 404.
func (c *AkumaClient) GetTenantPolicyDraft(ctx context.Context, sourceID string) (*AkumaTenantPolicyDraft, error) {
	path, err := akumaTenantPath(sourceID, "tenant-policy/draft")
	if err != nil {
		return nil, err
	}
	data, err := c.http.get(ctx, path)
	if err != nil {
		return nil, err
	}
	return parseAkumaTenantPolicyDraft(data)
}

func (d *AkumaTenantPolicyDraftInput) valid() bool {
	if d == nil || d.Policy.TableScopes != nil && !validAkumaTableScopes(*d.Policy.TableScopes) ||
		d.ExpectedDraftID != nil && akumaAnyBlank(*d.ExpectedDraftID) || d.ExpectedDraftVersion != nil && *d.ExpectedDraftVersion < 0 {
		return false
	}
	if contract := d.ReportingContract; contract != nil {
		switch contract.Disposition {
		case "replace":
			return contract.Contract != nil
		case "keep", "remove":
			return contract.Contract == nil
		}
		return false
	}
	return true
}

// SetTenantPolicyDraft stores the source's draft, or replaces it. The live policy
// does not change. A policy that breaks the rules is stored, and the draft's Problems
// say why it cannot be activated.
func (c *AkumaClient) SetTenantPolicyDraft(ctx context.Context, sourceID string, draft *AkumaTenantPolicyDraftInput) (*AkumaTenantPolicyDraft, error) {
	path, err := akumaTenantPath(sourceID, "tenant-policy/draft")
	if err != nil {
		return nil, err
	}
	if !draft.valid() {
		return nil, &KaizenError{Message: "invalid tenant policy draft", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.request(ctx, "PUT", path, draft)
	if err != nil {
		return nil, err
	}
	return parseAkumaTenantPolicyDraft(data)
}

// DeleteTenantPolicyDraft discards the draft and returns nil on HTTP 204.
func (c *AkumaClient) DeleteTenantPolicyDraft(ctx context.Context, sourceID string) error {
	path, err := akumaTenantPath(sourceID, "tenant-policy/draft")
	if err != nil {
		return err
	}
	return c.http.deleteNoContent(ctx, path)
}

// ActivateTenantPolicyDraft makes the draft the live policy, with what it says about
// the reporting contract, and discards it. Every earlier tenant token becomes
// invalid. When the draft or a revision in req is not the current one, it returns
// HTTP 409 and changes nothing: read them again.
func (c *AkumaClient) ActivateTenantPolicyDraft(ctx context.Context, sourceID string, req *AkumaActivateTenantPolicyDraftRequest) (*AkumaActivatedTenantPolicy, error) {
	path, err := akumaTenantPath(sourceID, "tenant-policy/draft/activate")
	if err != nil {
		return nil, err
	}
	if req == nil || akumaAnyBlank(req.DraftID) || !akumaContractHash.MatchString(req.DraftDigest) || req.ExpectedPolicyRevision < 0 ||
		req.ExpectedContractRevision < 0 || !req.Reviewed.valid() {
		return nil, &KaizenError{Message: "invalid tenant policy activation request", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.post(ctx, path, req)
	if err != nil {
		return nil, err
	}
	var activated AkumaActivatedTenantPolicy
	policy, _, err := parseAkumaWrittenPolicy(data, "reportingContract", &activated.ReportingContract, &activated.TokensInvalidated)
	if err != nil {
		return nil, err
	}
	activated.AkumaSourceTenantPolicy = *policy
	return &activated, nil
}

// MintTenantToken creates a short-lived bearer token for one tenant.
func (c *AkumaClient) MintTenantToken(ctx context.Context, sourceID string, req *AkumaTenantTokenRequest) (*AkumaTenantTokenResponse, error) {
	path, err := akumaTenantPath(sourceID, "tenant-tokens")
	if err != nil {
		return nil, err
	}
	if req == nil || (req.TenantValue == nil) == (req.TenantSchema == nil) ||
		req.TenantValue != nil && akumaAnyBlank(*req.TenantValue) ||
		req.TenantSchema != nil && akumaAnyBlank(*req.TenantSchema) ||
		req.TTLSeconds != nil && (*req.TTLSeconds < 60 || *req.TTLSeconds > 86400) ||
		req.Timezone != nil && !akumaValidTimezone(*req.Timezone) ||
		req.ExportMaxRows != 0 && (req.ExportMaxRows <= akumaDefaultRowCap || req.ExportMaxRows > 100000) {
		return nil, &KaizenError{Message: "invalid tenant token request", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.post(ctx, path, req)
	if err != nil {
		return nil, err
	}
	return req.parseReply(data)
}

// parseReply parses the reply to this request and refuses a token on other terms.
func (req *AkumaTenantTokenRequest) parseReply(data []byte) (*AkumaTenantTokenResponse, error) {
	var token AkumaTenantTokenResponse
	members, _ := akumaRawMembers(data)
	_, zoned := members["timezone"]
	_, exports := members["exportMaxRows"]
	if !akumaUnmarshalExact(data, &token) || !strings.HasPrefix(token.Token, "kzt_v1.") || akumaAnyBlank(token.SourceID, token.ExpiresAt) ||
		token.PolicyRevision < 1 || exports != (req.ExportMaxRows != 0) || token.ExportMaxRows != req.ExportMaxRows || (token.Mode != "column_scope" && token.Mode != "schema_per_tenant") ||
		zoned != (req.Timezone != nil) || zoned && token.Timezone != *req.Timezone {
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

func akumaDecodeSuggestion(raw json.RawMessage) (AkumaSuggestion, bool) {
	var s AkumaSuggestion
	fields, ok := akumaRawMembers(raw)
	return s, ok && akumaDecodeExact(fields, map[string]interface{}{
		"reason": &s.Reason, "schema": &s.Schema, "table": &s.Table, "column": &s.Column, "events": &s.Events,
		"lastSeenDay": &s.LastSeenDay, "action": &s.Action, "detail": &s.Detail,
	}) && s.Events >= 1 && !akumaAnyBlank(s.Reason, s.Schema, s.Table, s.LastSeenDay, s.Action)
}

func akumaDecodeReasonTotal(raw json.RawMessage) (AkumaReasonTotal, bool) {
	var total AkumaReasonTotal
	fields, ok := akumaRawMembers(raw)
	return total, ok && akumaDecodeExact(fields, map[string]interface{}{"reason": &total.Reason, "events": &total.Events}) &&
		total.Events >= 1 && !akumaAnyBlank(total.Reason)
}

// ListSuggestions returns what tenant queries were refused on or filtered on, with what
// to do about it now. Pass nil for the default number of days.
func (c *AkumaClient) ListSuggestions(ctx context.Context, sourceID string, req *AkumaListSuggestionsRequest) (*AkumaSuggestionsResponse, error) {
	path, err := akumaTenantPath(sourceID, "suggestions")
	if err != nil {
		return nil, err
	}
	days := 0
	if req != nil && req.Days != nil {
		if days = *req.Days; days < 1 || days > 30 {
			return nil, &KaizenError{Message: "invalid suggestions filters", Code: "INVALID_REQUEST"}
		}
		path += "?days=" + strconv.Itoa(days)
	}
	data, err := c.http.get(ctx, path)
	if err != nil {
		return nil, err
	}
	var result AkumaSuggestionsResponse
	fields, ok := akumaRawMembers(data)
	if ok && akumaDecodeExact(fields, map[string]interface{}{
		"sourceId": &result.SourceID, "days": &result.Days, "since": &result.Since,
		"subjectsSuppressed": &result.SubjectsSuppressed, "truncated": &result.Truncated,
	}) && !akumaAnyBlank(result.SourceID, result.Since) && result.Days >= 1 && result.Days <= 30 && (days == 0 || result.Days == days) {
		var signals, totals bool
		result.Signals, signals = akumaDecodeArray(fields["signals"], akumaDecodeSuggestion)
		result.ReasonTotals, totals = akumaDecodeArray(fields["reasonTotals"], akumaDecodeReasonTotal)
		if signals && totals && result.Signals != nil && result.ReasonTotals != nil && !(result.SubjectsSuppressed && len(result.Signals) != 0) {
			return &result, nil
		}
	}
	return nil, &KaizenError{Message: "invalid suggestions response", Code: "INVALID_RESPONSE"}
}

func akumaDecodeName(raw json.RawMessage) (name string, ok bool) {
	return name, !akumaRawNull(raw) && json.Unmarshal(raw, &name) == nil && !akumaAnyBlank(name)
}

func akumaDecodeInventoryTable(raw json.RawMessage) (AkumaInventoryTable, bool) {
	var table AkumaInventoryTable
	fields, ok := akumaRawMembers(raw)
	if !ok || !akumaDecodeExact(fields, map[string]interface{}{"name": &table.Name}) || akumaAnyBlank(table.Name) {
		return table, false
	}
	if served, sent := fields["servedAs"]; sent {
		if table.ServedAs, ok = akumaDecodeName(served); !ok {
			return table, false
		}
	}
	table.Columns, ok = akumaDecodeArray(fields["columns"], akumaDecodeName)
	return table, ok && table.Columns != nil
}

// GetSchemaInventory returns the names of a source's stored tables and columns. The API
// reads what is stored and opens no connection to the database.
func (c *AkumaClient) GetSchemaInventory(ctx context.Context, sourceID string) (*AkumaSchemaInventory, error) {
	path, err := akumaTenantPath(sourceID, "schema-inventory")
	if err != nil {
		return nil, err
	}
	data, err := c.http.get(ctx, path)
	if err != nil {
		return nil, err
	}
	var result AkumaSchemaInventory
	fields, ok := akumaRawMembers(data)
	if ok && akumaDecodeExact(fields, map[string]interface{}{
		"sourceId": &result.SourceID, "dialect": &result.Dialect, "schemaRevision": &result.SchemaRevision,
	}) && !akumaAnyBlank(result.SourceID, string(result.Dialect)) && result.SchemaRevision >= 0 {
		if result.Tables, ok = akumaDecodeArray(fields["tables"], akumaDecodeInventoryTable); ok && result.Tables != nil {
			return &result, nil
		}
	}
	return nil, &KaizenError{Message: "invalid schema inventory response", Code: "INVALID_RESPONSE"}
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

// tenantScopeChecker is what a tenantScope.checker says: the SQL's database,
// whether the server ran it in a transaction, whether it needs the time zone of
// the reply, and whether it asks for one row more than the cap.
type tenantScopeChecker struct{ mysql, dbTxn, sessionTZ, rowProbe bool }

// tenantScopeCheckers holds every checker value, looked up whole and never
// split. It is the only place that names one. Any other value is invalid.
var tenantScopeCheckers = map[string]tenantScopeChecker{
	"sql_parser_pg":                             {},
	"sql_parser_pg+db_txn":                      {dbTxn: true},
	"sql_parser_pg+session_tz":                  {sessionTZ: true},
	"sql_parser_pg+db_txn+session_tz":           {dbTxn: true, sessionTZ: true},
	"sql_parser_pg+row_probe":                   {rowProbe: true},
	"sql_parser_pg+db_txn+row_probe":            {dbTxn: true, rowProbe: true},
	"sql_parser_pg+session_tz+row_probe":        {sessionTZ: true, rowProbe: true},
	"sql_parser_pg+db_txn+session_tz+row_probe": {dbTxn: true, sessionTZ: true, rowProbe: true},
	"sql_parser_mysql":                          {mysql: true},
	"sql_parser_mysql+row_probe":                {mysql: true, rowProbe: true},
}

// The mode alone decides rlsArmed. An armed setting needs a transaction, but the
// server also runs SQL in one without arming a setting.
func (r *AkumaTenantScopeReceipt) valid() bool {
	if r == nil {
		return false
	}
	checker, ok := tenantScopeCheckers[r.Checker]
	return ok && r.Verified && r.ScopedTables >= 0 && r.SharedReferenceTables >= 0 &&
		(r.Mode == "column_ast" || r.Mode == "column_ast_and_rls" || r.Mode == "schema_per_tenant") &&
		r.RLSArmed == (r.Mode == "column_ast_and_rls") && (!r.RLSArmed || checker.dbTxn)
}

func akumaDecodeRowBound(raw json.RawMessage) (*AkumaRowBound, bool) {
	var b AkumaRowBound
	fields, ok := akumaRawMembers(raw)
	if !ok || !akumaDecodeExact(fields, map[string]interface{}{
		"cap": &b.Cap, "sqlLimit": &b.SQLLimit, "source": &b.Source, "probe": &b.Probe, "probeRequested": &b.ProbeRequested,
	}) {
		return nil, false
	}
	for name, out := range map[string]any{"offset": &b.Offset, "rebound": &b.Rebound} {
		if value, exists := fields[name]; exists && (akumaRawNull(value) || json.Unmarshal(value, out) != nil) {
			return nil, false
		}
	}
	return &b, true
}

// akumaDefaultRowCap is the largest cap a request gets without declaring the
// row probe, and the most rows the buffered runners hold in memory.
const akumaDefaultRowCap = 1000

// matches reports whether the bound is one the server issues with this checker.
// Only a reply without a probe may omit it.
func (b *AkumaRowBound) matches(checker tenantScopeChecker) bool {
	if b == nil {
		return !checker.rowProbe
	}
	if b.Cap < 1 || b.SQLLimit < 1 || b.Offset != nil && *b.Offset < 0 || b.Probe != checker.rowProbe ||
		b.Source != "injected" && b.Source != "query" && b.Source != "saved" ||
		b.Rebound && b.Source != "injected" || b.Cap > akumaDefaultRowCap && !b.ProbeRequested {
		return false
	}
	if b.Probe {
		return b.ProbeRequested && b.SQLLimit-1 == b.Cap
	}
	return b.SQLLimit <= b.Cap
}

var (
	akumaContractHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
	akumaTimezone     = regexp.MustCompile(`^[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+){0,2}$`)
)

// akumaValidTimezone has the server's limit of 64 bytes.
func akumaValidTimezone(name string) bool { return len(name) <= 64 && akumaTimezone.MatchString(name) }

// akumaDecodePresent decodes the members that exist. Null is not a value.
func akumaDecodePresent(members map[string]json.RawMessage, fields map[string]interface{}) bool {
	for key, dst := range fields {
		if raw, present := members[key]; present && (akumaRawNull(raw) || json.Unmarshal(raw, dst) != nil) {
			return false
		}
	}
	return true
}

// UnmarshalJSON refuses a receipt without a member that every receipt has, or
// with null or the zero value for one that can be absent. A Go struct reads each
// as the zero value, so without this a reply from encoding/json could pass
// validReporting, which checks the values. Unknown members are ignored.
func (r *AkumaReportingReceipt) UnmarshalJSON(raw []byte) error {
	var decoded AkumaReportingReceipt
	var rules, measures json.RawMessage
	members, ok := akumaRawMembers(raw)
	ok = ok && akumaDecodeExact(members, map[string]interface{}{"verified": &decoded.Verified, "checker": &decoded.Checker, "rules": &rules}) &&
		akumaDecodePresent(members, map[string]interface{}{
			"contractRevision": &decoded.ContractRevision, "contractHash": &decoded.ContractHash, "timezone": &decoded.Timezone,
		}) && (members["contractRevision"] == nil || decoded.ContractRevision != 0) &&
		(members["contractHash"] == nil || decoded.ContractHash != "") && (members["timezone"] == nil || decoded.Timezone != "")
	if ok {
		members, ok = akumaRawMembers(rules)
	}
	ok = ok && akumaDecodeExact(members, map[string]interface{}{
		"requiredFilters": &decoded.Rules.RequiredFilters, "enumColumns": &decoded.Rules.EnumColumns, "unitColumns": &decoded.Rules.UnitColumns, "measures": &measures,
	})
	if ok {
		decoded.Rules.Measures, ok = akumaDecodeArray(measures, akumaDecodeString)
	}
	if !ok {
		return &KaizenError{Message: "invalid interactive reporting", Code: "INVALID_RESPONSE"}
	}
	*r = decoded
	return nil
}

// UnmarshalJSON refuses null for reporting, which a pointer reads as no receipt,
// so that ExecuteVerified would run the SQL as if the source had no contract.
// AkumaColumnMetadataList refuses null for columnMetadata. An error leaves a new
// reply empty, which ExecuteVerified refuses too.
func (r *AkumaInteractiveQueryResponse) UnmarshalJSON(raw []byte) error {
	type plain AkumaInteractiveQueryResponse
	decoded := struct {
		plain
		Reporting json.RawMessage `json:"reporting"`
	}{plain: plain(*r)}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	if decoded.Reporting != nil {
		if akumaRawNull(decoded.Reporting) {
			return &KaizenError{Message: "invalid interactive reporting", Code: "INVALID_RESPONSE"}
		}
		if err := json.Unmarshal(decoded.Reporting, &decoded.plain.Reporting); err != nil {
			return err
		}
	}
	*r = AkumaInteractiveQueryResponse(decoded.plain)
	return nil
}

// UnmarshalJSON refuses null, which a slice reads as no metadata.
func (l *AkumaColumnMetadataList) UnmarshalJSON(raw []byte) error {
	entries, ok := akumaDecodeArray(raw, akumaDecodeColumnMetadata)
	if !ok || entries == nil {
		return &KaizenError{Message: "invalid interactive columnMetadata", Code: "INVALID_RESPONSE"}
	}
	*l = entries
	return nil
}

// UnmarshalJSON refuses a missing or null member that every entry has.
func (m *AkumaColumnMetadata) UnmarshalJSON(raw []byte) error {
	decoded, ok := akumaDecodeColumnMetadata(raw)
	if !ok {
		return &KaizenError{Message: "invalid interactive columnMetadata", Code: "INVALID_RESPONSE"}
	}
	*m = decoded
	return nil
}

func akumaDecodeString(raw json.RawMessage) (value string, ok bool) {
	return value, !akumaRawNull(raw) && json.Unmarshal(raw, &value) == nil
}

func akumaDecodeColumnMetadata(raw json.RawMessage) (AkumaColumnMetadata, bool) {
	var m AkumaColumnMetadata
	members, ok := akumaRawMembers(raw)
	if !ok || !akumaDecodeExact(members, map[string]interface{}{"index": &m.Index, "name": &m.Name}) || !akumaDecodePresent(members, map[string]interface{}{
		"table": &m.Table, "column": &m.Column, "aggregate": &m.Aggregate, "measure": &m.Measure,
	}) {
		return m, false
	}
	if raw, present := members["enum"]; present {
		var values map[string]json.RawMessage
		m.Enum = &AkumaColumnEnum{Values: map[string]string{}}
		enum, ok := akumaRawMembers(raw)
		if !ok || !akumaDecodeExact(enum, map[string]interface{}{"type": &m.Enum.Type, "values": &values}) {
			return m, false
		}
		for code, raw := range values {
			if m.Enum.Values[code], ok = akumaDecodeString(raw); !ok {
				return m, false
			}
		}
	}
	if raw, present := members["unit"]; present {
		m.Unit = &AkumaColumnUnit{}
		unit, ok := akumaRawMembers(raw)
		if !ok || !akumaDecodeExact(unit, map[string]interface{}{"unit": &m.Unit.Unit, "scale": &m.Unit.Scale}) || !akumaDecodePresent(unit, map[string]interface{}{
			"currencyColumn": &m.Unit.CurrencyColumn, "currency": &m.Unit.Currency, "currencyOutput": &m.Unit.CurrencyOutput,
		}) || unit["currencyOutput"] != nil && m.Unit.CurrencyOutput == "" {
			return m, false
		}
	}
	return m, true
}

// validReporting checks the values of Reporting and ColumnMetadata, on a parsed
// reply and again before ExecuteVerified, whose caller can build or change one.
func (r *AkumaInteractiveQueryResponse) validReporting() bool {
	if r.Reporting == nil {
		return r.ColumnMetadata == nil && (r.TenantScope == nil || !tenantScopeCheckers[r.TenantScope.Checker].sessionTZ)
	}
	if r.Status != AkumaInteractiveQueryStatusCompleted || r.Code != "" || !r.TenantScope.valid() {
		return false
	}
	tenant, checker := tenantScopeCheckers[r.TenantScope.Checker], "reporting_ast_pg"
	if tenant.mysql {
		checker = "reporting_ast_mysql"
	}
	receipt, rules := r.Reporting, r.Reporting.Rules
	if !receipt.Verified || receipt.Checker != checker || rules.RequiredFilters < 0 || rules.EnumColumns < 0 || rules.UnitColumns < 0 || rules.Measures == nil {
		return false
	}
	// A receipt names a contract, a time zone or both.
	if (receipt.Timezone != "") != tenant.sessionTZ || tenant.sessionTZ && !akumaValidTimezone(receipt.Timezone) {
		return false
	}
	if receipt.ContractRevision == 0 && receipt.ContractHash == "" {
		return tenant.sessionTZ && r.ColumnMetadata == nil
	}
	if receipt.ContractRevision < 1 || !akumaContractHash.MatchString(receipt.ContractHash) {
		return false
	}
	names, indexes := make(map[string]int), make(map[int]bool)
	for _, column := range r.ColumnMetadata {
		if column.Index < 0 || indexes[column.Index] || column.Enum != nil && (column.Enum.Values == nil || column.Enum.Type != "integer" && column.Enum.Type != "string") {
			return false
		}
		indexes[column.Index] = true
		names[column.Name]++
	}
	for _, column := range r.ColumnMetadata {
		if column.Unit == nil {
			continue
		}
		if column.Unit.Unit != "minor" || column.Unit.Scale < 0 || column.Unit.Scale > 6 {
			return false
		}
		// The currency is read from exactly one other column.
		if output := column.Unit.CurrencyOutput; output != "" {
			others := names[output]
			if column.Name == output {
				others--
			}
			if others != 1 {
				return false
			}
		}
	}
	return true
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

// SetSchema persists a manual schema source used by Akuma query generation. To replace
// the schema of a source that has a tenant policy, set ExpectedTenantPolicyRevision, and
// TenantPolicy when the policy changes with it. An error with an HTTP status from 400 to
// 499 means that nothing was written. After any other error the outcome is unknown: read
// the policy again before you repeat the request.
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
