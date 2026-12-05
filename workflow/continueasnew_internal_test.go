package workflow

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

type fakeHistory struct {
	suggested bool
	length    int
}

func (f fakeHistory) GetContinueAsNewSuggested() bool { return f.suggested }
func (f fakeHistory) GetCurrentHistoryLength() int    { return f.length }

func TestShouldContinueAsNew_Thresholds(t *testing.T) {
	cases := []struct {
		name string
		info fakeHistory
		opts ContinueAsNewOptions
		want bool
	}{
		{"short history", fakeHistory{length: 100}, ContinueAsNewOptions{}, false},
		{"server suggests", fakeHistory{suggested: true, length: 100}, ContinueAsNewOptions{}, true},
		{"default limit reached", fakeHistory{length: DefaultMaxHistoryLength}, ContinueAsNewOptions{}, true},
		{"just below default", fakeHistory{length: DefaultMaxHistoryLength - 1}, ContinueAsNewOptions{}, false},
		{"custom limit reached", fakeHistory{length: 500}, ContinueAsNewOptions{MaxHistoryLength: 500}, true},
		{"custom limit not reached", fakeHistory{length: 499}, ContinueAsNewOptions{MaxHistoryLength: 500}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, shouldContinueAsNew(c.info, c.opts))
		})
	}
}
