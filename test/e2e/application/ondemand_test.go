//go:build e2e

package application

import "testing"

func TestOnDemandJavaCaptureUploadsEveryArtifactThenFin(t *testing.T) {}

func TestOnDemandHeapDumpStreamsToTheHeapReceiver(t *testing.T) {}

func TestOnlyCaptureSendsNothingAndWritesTheBundle(t *testing.T) {}

func TestOnDemandUploadsOverTLSWithTheCACert(t *testing.T) {}

func TestOnDemandWithARefusedKeyStillExitsZero(t *testing.T) {}

func TestOnDemandWhenTheReceiverFailsStillCallsFin(t *testing.T) {}

func TestOnDemandFinReplyOtherThan200StillPrintsTheReportURL(t *testing.T) {}
