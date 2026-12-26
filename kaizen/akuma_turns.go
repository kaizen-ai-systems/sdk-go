package kaizen

import (
	"regexp"
	"strings"
)

// Invariants:
//  1. The API keeps nothing between two tenant turns. The helpers only copy what
//     the caller kept into the next request, and send nothing themselves.
//  2. A kzc_v1. token never reaches ConsumeClarification's call, and no other
//     token reaches a stateless answer.
//  3. A clarification that does not have the full form is refused at parse, so a
//     caller never shows a choice that it cannot name.

const (
	statelessPrefix = "kzc_v1."
	// AkumaClarificationKindTenantStateless is the AkumaClarification.Kind that
	// AnswerClarification answers.
	AkumaClarificationKindTenantStateless = "tenant_stateless"
	// AkumaClarificationsStateless is the one value of AkumaQueryRequest.Clarifications.
	AkumaClarificationsStateless = "stateless"

	turnIdentifier = `[A-Za-z_][A-Za-z0-9_]{0,62}`
)

var (
	statelessToken = regexp.MustCompile(`\Akzc_v1\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\z`)
	turnName       = regexp.MustCompile(`\A` + turnIdentifier + `\z`)
	turnQualified  = regexp.MustCompile(`\A` + turnIdentifier + `\.` + turnIdentifier + `\z`)
	turnMeasure    = regexp.MustCompile(`\A[a-z][a-z0-9_]{0,47}\z`)
	turnCode       = regexp.MustCompile(`\A[A-Za-z0-9_.:+-](?:[A-Za-z0-9_.:+ -]{0,62}[A-Za-z0-9_.:+-])?\z`)
)

func isStatelessToken(token string) bool {
	return strings.HasPrefix(strings.TrimSpace(token), statelessPrefix)
}

// valid reports whether a reference has exactly the members of its kind.
func (r *AkumaClarificationRef) valid() bool {
	if r == nil {
		return false
	}
	if r.Kind == "measure" {
		return turnMeasure.MatchString(r.Name) && *r == AkumaClarificationRef{Kind: r.Kind, Name: r.Name}
	}
	table := turnQualified
	if r.TenantSchema {
		table = turnName
	}
	if r.Name != "" || !table.MatchString(r.Table) {
		return false
	}
	switch r.Kind {
	case "table":
		return r.Column == "" && r.Code == ""
	case "column", "time_column":
		return turnName.MatchString(r.Column) && r.Code == ""
	case "enum_value":
		return turnName.MatchString(r.Column) && turnCode.MatchString(r.Code) && !strings.Contains(r.Code, "--")
	}
	return false
}

// validStatelessForm reports whether a clarification that the interactive parser
// accepted is an ordinary one, or a stateless one in its full form.
func (c *AkumaClarification) validStatelessForm() bool {
	if c.Kind != AkumaClarificationKindTenantStateless && !isStatelessToken(c.ClarificationToken) {
		return true
	}
	if c.Kind != AkumaClarificationKindTenantStateless || !statelessToken.MatchString(c.ClarificationToken) || len(c.Options) > 3 {
		return false
	}
	for _, option := range c.Options {
		if !option.Ref.valid() {
			return false
		}
	}
	return true
}

func invalidTurn(message string) error {
	return &KaizenError{Message: message, Code: "INVALID_REQUEST"}
}

// FollowUpFrom returns the FollowUp of a request that refers to an earlier answer.
// Pass a completed reply that has a receipt, unchanged, and the question that it
// answered.
func FollowUpFrom(reply *AkumaInteractiveQueryResponse, question string) (*AkumaFollowUp, error) {
	switch {
	case reply == nil || reply.Status != AkumaInteractiveQueryStatusCompleted || reply.Result == nil || akumaAnyBlank(reply.Result.SQL):
		return nil, invalidTurn("expected a completed reply with SQL")
	case akumaAnyBlank(reply.Receipt):
		return nil, invalidTurn("the reply has no receipt: ask the first question with Receipts: AkumaReceiptsSigned")
	case akumaAnyBlank(question):
		return nil, invalidTurn("expected the question that the reply answered")
	}
	return &AkumaFollowUp{PriorQuestion: question, PriorSQL: reply.Result.SQL, Receipt: reply.Receipt}, nil
}

// AnswerClarification returns the request that answers a stateless clarification:
// a copy of the original request with the choice in place of Clarifications. Send
// it with QueryInteractive. It is a second billed question.
func AnswerClarification(req *AkumaInteractiveQueryRequest, reply *AkumaInteractiveQueryResponse, optionID string) (*AkumaInteractiveQueryRequest, error) {
	if req == nil || akumaAnyBlank(req.Prompt) {
		return nil, invalidTurn("expected the request that led to the clarification")
	}
	if reply == nil || reply.Status != AkumaInteractiveQueryStatusNeedsClarification || reply.Clarification == nil || akumaAnyBlank(reply.Clarification.ClarificationToken) {
		return nil, invalidTurn("expected a reply that needs a clarification")
	}
	token := reply.Clarification.ClarificationToken
	if !isStatelessToken(token) {
		return nil, invalidTurn("this clarification is stored by Kaizen: answer it with ConsumeClarification")
	}
	for _, option := range reply.Clarification.Options {
		if option.ID == optionID {
			answer := *req
			answer.Clarifications = ""
			answer.ClarificationReply = &AkumaClarificationReply{Token: token, OptionID: optionID}
			return &answer, nil
		}
	}
	return nil, invalidTurn("optionID is not an option of this clarification")
}
