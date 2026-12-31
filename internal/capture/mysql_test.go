package capture

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"yc-agent/internal/capture/mysql"
	"yc-agent/internal/config"
)

func TestEveryMySQLArtifactHasADataType(t *testing.T) {
	metadata := mysql.NewMetadata(mysql.Target{}, "test", time.Now(), "")

	seen := map[string]bool{}

	collectors := mysql.WithLogHistory(mysql.Collectors(metadata, "all", time.Second, time.Minute, 5*time.Minute), time.Now())

	for _, collector := range collectors {
		artifact := collector.Artifact()

		dt := mySampledDataType(artifact)
		assert.NotEmpty(t, dt, "%s would be written and never uploaded", artifact.Name)
		assert.False(t, seen[dt], "%s shares a dt", artifact.Name)
		assert.Equal(t, artifact.Name+".txt", artifact.FileName)

		seen[dt] = true
	}

	assert.Len(t, seen, 17, "the sixteen sampled files and the log history")
	assert.True(t, seen["myLogHistory"])
}

func TestMySQLFrequencyFloorIsTheStatementTimeout(t *testing.T) {
	assert.Equal(t, mysql.StatementTimeout, config.MinFrequency,
		"config floors frequency at the capture's per-statement timeout; the packages do not "+
			"import each other, so the spellings are pinned equal here")
}

func TestMySQLTargetRedactsThroughEveryVerb(t *testing.T) {
	task := &MySQLCapture{Target: &config.MySQL{DBTarget: config.DBTarget{Host: "db", Password: "s3cret"}}}

	for _, rendered := range []string{fmt.Sprintf("%v", task), fmt.Sprintf("%+v", task), fmt.Sprintf("%#v", task)} {
		assert.NotContains(t, rendered, "s3cret")
	}

	target := mysqlTarget(&config.MySQL{DBTarget: config.DBTarget{
		Host: "db", Port: 3306, TLS: &config.TargetTLS{VerifyServerCertificate: new(bool)},
	}})
	assert.False(t, target.TLS.Disabled)
	assert.Equal(t, "skip-verify", target.TLS.Mode())
}

func TestAMariaDBTargetIsAWarning(t *testing.T) {
	logs := captureLogOutput(t)

	warnMariaDB(mysql.Metadata{MySQLVariant: mysql.VariantMySQL, Version: "8.4.3"})
	assert.Empty(t, logs.String())

	warnMariaDB(mysql.Metadata{MySQLVariant: mysql.VariantMariaDB, Version: "10.11.6-MariaDB"})
	assert.Contains(t, logs.String(), `"level":"warn"`)
	assert.Contains(t, logs.String(), "MariaDB (server version 10.11.6-MariaDB), which this capture does not support")
}

func TestMySQLArtifactMessagesSayWhyTheWindowStopped(t *testing.T) {
	artifact := mysql.Artifact{Name: "my_sessions", FileName: "my_sessions.txt"}

	stopped := mysqlArtifactMessage(mysql.ArtifactResult{
		Artifact: artifact, Status: mysql.StatusCancelled, SamplesExpected: 2, SamplesWritten: 1,
	})
	assert.Equal(t, "my_sessions.txt written (1/2 samples); stopped early: the agent was stopped before the capture window ended", stopped)

	cut := mysqlArtifactMessage(mysql.ArtifactResult{
		Artifact: artifact, Status: mysql.StatusDeadlineExceeded, SamplesExpected: 2, SamplesWritten: 1,
	})
	assert.Equal(t, "my_sessions.txt written (1/2 samples); cut off at the end of the capture window: a read was still running past it", cut)
}

func TestTheMariaDBWarningIsNotRepeatedInTheMetadataSummary(t *testing.T) {
	summary := mysqlArtifactSummary(
		mysql.ArtifactResult{Artifact: mysql.Artifact{Name: "my_metadata", FileName: MySQLMetadataFileName}},
		mysql.Metadata{MySQLVariant: mysql.VariantMariaDB, LogAccess: "direct", AgentOnDBHost: "yes"},
	)

	assert.Equal(t, MySQLMetadataFileName+" written (mysql_variant=mariadb, log_access=direct, agent_on_db_host=yes)", summary)
}
