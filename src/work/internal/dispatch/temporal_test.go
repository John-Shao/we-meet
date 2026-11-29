package dispatch

import (
	"errors"
	"fmt"
	"testing"

	"go.temporal.io/api/serviceerror"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestWorkflowNotFoundRecognizesTemporalAndGRPCErrors(t *testing.T) {
	for _, testCase := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "temporal sdk", err: serviceerror.NewNotFound("workflow not found"), want: true},
		{name: "wrapped temporal sdk", err: fmt.Errorf("describe: %w", serviceerror.NewNotFound("workflow not found")), want: true},
		{name: "grpc", err: status.Error(codes.NotFound, "workflow not found"), want: true},
		{name: "unavailable", err: status.Error(codes.Unavailable, "temporarily unavailable"), want: false},
		{name: "other", err: errors.New("other"), want: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := workflowNotFound(testCase.err); got != testCase.want {
				t.Fatalf("workflowNotFound(%v) = %t, want %t", testCase.err, got, testCase.want)
			}
		})
	}
}
