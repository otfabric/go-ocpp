// SPDX-License-Identifier: MIT

package ocpp

import (
	"context"
	"errors"
	"testing"
)

func TestDecisionOutcomeString(t *testing.T) {
	for o, want := range map[DecisionOutcome]string{
		DecisionAllowed: "allowed", DecisionRefused: "refused", DecisionFailed: "failed", DecisionEnded: "ended",
		0: "DecisionOutcome(0)", 200: "DecisionOutcome(200)",
	} {
		if got := o.String(); got != want {
			t.Errorf("DecisionOutcome(%d).String() = %q, want %q", uint8(o), got, want)
		}
	}
}

func TestMessageAuthorizerFunc(t *testing.T) {
	refused := errors.New("refused")
	var got MessageRequest
	a := MessageAuthorizerFunc(func(_ context.Context, r MessageRequest) error { got = r; return refused })
	r := MessageRequest{CallInfo: CallInfo{Action: "Reset"}, Send: true}
	if err := a.AuthorizeMessage(context.Background(), r); !errors.Is(err, refused) || got.Action != "Reset" || !got.Send {
		t.Errorf("AuthorizeMessage = %v, request %+v", err, got)
	}
}
