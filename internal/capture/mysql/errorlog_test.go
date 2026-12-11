package mysql

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsCrashReportStart(t *testing.T) {
	for _, tt := range []struct {
		line string
		want bool
	}{
		{"12:53:47 UTC - mysqld got signal 11 ;", true},
		{"2026-12-11T12:35:02Z UTC - mysqld got signal 11 ;", true},
		{"12:53:47 UTC - mysqld got exception 0xc0000005 ;", true},
		{"2026-12-11T12:35:02Z UTC - mysqld got signal 6 ;", true},
		{"2026-12-11T12:53:56.187828Z 0 [System] [MY-010116] [Server] /usr/sbin/mysqld (mysqld 8.0.27) starting as process 1", false},
		{"Query (7fff74038c48): SELECT '12:53:47 UTC - mysqld got signal 11 ;'", false},
		{"12:53:47 UTC - mysqld got signal ;", false},
		{"TRANSACTION 1817, ACTIVE 6 sec starting index read", false},
	} {
		assert.Equal(t, tt.want, isCrashReportStart(tt.line), "%q", tt.line)
	}
}

func TestIsCrashReportQuery(t *testing.T) {
	for _, tt := range []struct {
		line string
		want bool
	}{
		{"Query (7fff74038c48): SELECT SLEEP(40), 'rev-crash-quoted' AS a", true},
		{"Query (ffff1c000b90): SELECT 1", true},
		{"Query (0x7FFF74038C48): SELECT 1", true},
		{"Query OK, 1 row affected", false},
		{"UPDATE t SET note = 'Query (7fff74038c48): x'", false},
		{" Query (7fff74038c48): SELECT 1", false},
	} {
		assert.Equal(t, tt.want, isCrashReportQuery(tt.line), "%q", tt.line)
	}
}
