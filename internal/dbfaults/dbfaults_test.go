package dbfaults

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenRefusesATargetNotMarkedDisposable(t *testing.T) {
	_, err := Open(context.Background(), Target{Host: "127.0.0.1", Port: 1}, Options{})

	require.ErrorContains(t, err, "not marked disposable")
}

func TestOpenMySQLRefusesATargetNotMarkedDisposable(t *testing.T) {
	_, err := OpenMySQL(context.Background(), Target{Host: "127.0.0.1", Port: 1}, Options{})

	require.ErrorContains(t, err, "not marked disposable")
}
