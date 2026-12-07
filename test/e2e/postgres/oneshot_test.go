//go:build e2e

package postgres

import "testing"

func TestCaptureFromAnotherMachineUploadsEveryFile(t *testing.T) {}

func TestCaptureOnTheDatabaseHostAddsTheLogAndHostFiles(t *testing.T) {}

func TestOnlyCaptureKeepsTheCaptureInABundleAndSendsNothing(t *testing.T) {}

func TestStoppingACaptureEarlySendsWhatItHas(t *testing.T) {}
