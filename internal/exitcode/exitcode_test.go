package exitcode

import (
	"errors"
	"fmt"
	"testing"
)

func TestCode(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{nil, OK},
		{errors.New("x"), Fail},
		{&Error{Code: Quota, Err: errors.New("x")}, Quota},
		{fmt.Errorf("run: %w", &Error{Code: Tripwire, Err: errors.New("x")}), Tripwire},
	}
	for _, tt := range tests {
		if got := Code(tt.err); got != tt.want {
			t.Errorf("Code(%v) = %d, want %d", tt.err, got, tt.want)
		}
	}
}
