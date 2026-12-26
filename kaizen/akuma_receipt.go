package kaizen

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

// Invariants:
//  1. A receipt is decoded without its key, so these checks find a damaged or
//     mixed-up reply. They never prove that Kaizen wrote it.
//  2. Parsing and the runner use the same two functions, and the runner calls
//     them before any I/O.

const (
	receiptPrefix   = "kzr_v1."
	receiptMaxBytes = 4096 // after the prefix
	receiptMaxInt   = 999_999_999_999_999
)

// receiptClaims are the claims of a version 1 receipt, in wire order. The
// server encodes them with encoding/json too.
type receiptClaims struct {
	Version        int64  `json:"v"`
	Type           string `json:"typ"`
	KeyVersion     int64  `json:"kid"`
	Owner          string `json:"uid"`
	Source         string `json:"sid"`
	TenantHash     string `json:"tsh"`
	Revision       int64  `json:"rev"`
	ContractHash   string `json:"rc"`
	Dialect        string `json:"dia"`
	Checker        string `json:"chk"`
	Timezone       string `json:"tz,omitempty"`
	SQLHash        string `json:"sql"`
	QuestionHash   string `json:"q"`
	Origin         string `json:"org"`
	Cap            int64  `json:"cap"`
	SQLLimit       int64  `json:"lim"`
	LimitSource    string `json:"ls"`
	Probe          int64  `json:"pb"`
	ProbeRequested int64  `json:"pr"`
	Issued         int64  `json:"iat"`
	Expires        int64  `json:"exp"`
	ID             string `json:"jti"`
}

// decodeReceipt reads the claims of a receipt under the server's strict rules.
func decodeReceipt(receipt string) (c receiptClaims, ok bool) {
	body, ok := strings.CutPrefix(receipt, receiptPrefix)
	payload, signature, dotted := strings.Cut(body, ".")
	if !ok || !dotted || len(body) > receiptMaxBytes || strings.ContainsAny(body, "\r\n") {
		return c, false
	}
	strict := base64.RawURLEncoding.Strict()
	mac, macErr := strict.DecodeString(signature)
	raw, err := strict.DecodeString(payload)
	if macErr != nil || len(mac) != sha256.Size || err != nil || json.Unmarshal(raw, &c) != nil {
		return c, false
	}
	for _, n := range []int64{c.KeyVersion, c.Revision, c.Issued, c.Expires} {
		if n < 0 || n > receiptMaxInt {
			return c, false
		}
	}
	// An unknown, repeated, missing, null or renamed claim does not encode back
	// to the same bytes.
	again, err := json.Marshal(c)
	return c, err == nil && bytes.Equal(again, raw) && c.Version == 1 && c.Type == "qr"
}

// validReceipt reports whether a receipt describes this reply. scope, bound and
// reporting are valid and match each other. reporting is nil in a reply that was
// checked against no contract and has no time zone.
func validReceipt(receipt, sqlText string, scope *AkumaTenantScopeReceipt, bound *AkumaRowBound, reporting *AkumaReportingReceipt) bool {
	c, ok := decodeReceipt(receipt)
	if !ok || scope == nil || bound == nil {
		return false
	}
	contract, timezone := "", ""
	if reporting != nil {
		contract, timezone = reporting.ContractHash, reporting.Timezone
	}
	dialect, sum := "postgres", sha256.Sum256([]byte(sqlText))
	if tenantScopeCheckers[scope.Checker].mysql {
		dialect = "mysql"
	}
	bit := func(set bool) int64 {
		if set {
			return 1
		}
		return 0
	}
	verified, injected := c.Origin == "verified", c.LimitSource == "injected"
	return c.SQLHash == hex.EncodeToString(sum[:]) && c.ContractHash == contract && c.Timezone == timezone &&
		c.Checker == scope.Checker && c.Dialect == dialect &&
		c.Cap == int64(bound.Cap) && c.SQLLimit == int64(bound.SQLLimit) && c.LimitSource == bound.Source &&
		c.Probe == bit(bound.Probe) && c.ProbeRequested == bit(bound.ProbeRequested) &&
		// AkumaRowBound.matches has checked how these values depend on each other,
		// apart from an injected limit and the origin.
		(!injected || c.SQLLimit == c.Cap+c.Probe) &&
		(verified || c.Origin == "generated" || c.Origin == "clarified" || c.Origin == "followup") &&
		verified == (c.QuestionHash == "") && (injected || verified == (c.LimitSource == "saved"))
}

// akumaDecodeScopeSummary checks the members that every version has and
// decodes the rest as far as this version knows it.
func akumaDecodeScopeSummary(raw json.RawMessage) (*AkumaScopeSummary, bool) {
	var s AkumaScopeSummary
	members, ok := akumaRawMembers(raw)
	if !ok || !akumaDecodeExact(members, map[string]interface{}{
		"version": &s.Version, "detail": &s.Detail, "complete": &s.Complete, "text": &s.Text,
	}) {
		return nil, false
	}
	// A later version may give a nested member another type. It stays zero.
	var mismatch *json.UnmarshalTypeError
	if err := json.Unmarshal(raw, &s); err != nil && !errors.As(err, &mismatch) || !s.valid() {
		return nil, false
	}
	for i := range s.Units {
		switch s.Units[i].Aggregate {
		case "none", "sum", "avg", "min", "max":
		default:
			s.Units[i].Aggregate = "other"
		}
	}
	return &s, true
}

// valid reports whether every list is present.
func (s *AkumaScopeSummary) valid() bool {
	return s.Reads != nil && s.Structure.RepeatedTables != nil && s.Filters != nil && s.Unlisted.Kinds != nil &&
		s.Grouping != nil && s.Units != nil && s.Sort != nil
}
