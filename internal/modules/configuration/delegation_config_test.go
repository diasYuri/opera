package config_test

import (
	"testing"

	"github.com/diasYuri/opera/internal/modules/configuration"
)

func TestDelegationHasNoActivationSetting(t *testing.T) {
	if _, err := config.Load(fixture(t, "[agents]\ndelegation='off'", "")); err == nil {
		t.Fatal("unexpected delegation switch")
	}
}
