package mysql

import (
	"encoding/csv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// sampleBlock is one block of an M3 sample: its sample line, and its body's CSV
// records, the column line first.
type sampleBlock struct {
	line    string
	records [][]string
}

func blockOf(t *testing.T, file, source string) sampleBlock {
	t.Helper()

	lines := strings.Split(file, "\n")

	for i, line := range lines {
		if !strings.HasPrefix(line, "# sample_id=") || !strings.Contains(line, " source="+source+" ") {
			continue
		}

		end := i + 1
		for end < len(lines) && lines[end] != "" && !strings.HasPrefix(lines[end], "# ") {
			end++
		}

		reader := csv.NewReader(strings.NewReader(strings.Join(lines[i+1:end], "\n")))
		reader.FieldsPerRecord = -1

		records, err := reader.ReadAll()
		require.NoError(t, err, "the %s block's body", source)
		require.NotEmpty(t, records, "the %s block has a column line", source)

		return sampleBlock{line: line, records: records}
	}

	t.Fatalf("no %s block in:\n%s", source, file)

	return sampleBlock{}
}

// rows are the block's records under its column names.
func (b sampleBlock) rows() []map[string]string {
	var rows []map[string]string

	for _, record := range b.records[1:] {
		row := map[string]string{}
		for i, column := range b.records[0] {
			row[column] = record[i]
		}

		rows = append(rows, row)
	}

	return rows
}

// column is the named column of every row.
func (b sampleBlock) column(name string) []string {
	var values []string
	for _, row := range b.rows() {
		values = append(values, row[name])
	}

	return values
}
