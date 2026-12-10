package config

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// dbKey is the database block's key under options:, which starts every message about it.
const dbKey = "db"

// The engines the db: block's engine: key takes, the tokens every block header writes as engine=.
const (
	EnginePostgres = "postgres"
	EngineMySQL    = "mysql"
)

// engines are the values engine: takes, in the order messages list them.
var engines = []string{EnginePostgres, EngineMySQL}

// dbEntry is one db: entry as an engine reads it: engine: beside that engine's keys.
type dbEntry[T any] struct {
	Engine string `yaml:"engine"`
	Target T      `yaml:",inline"`
}

// entryDecodeError is a value in the entry the decoder could not read, such as a port
// that is not a number; ParseFlags reports it as it reports the rest of the file's.
type entryDecodeError struct{ err error }

func (e *entryDecodeError) Error() string { return e.err.Error() }
func (e *entryDecodeError) Unwrap() error { return e.err }

// decodeConfigFile decodes a -c document into c, then its db: block into c.Postgres or c.MySQL.
func decodeConfigFile(path string, doc *yaml.Node, c *Config) error {
	if err := doc.Decode(c); err != nil {
		return wrapConfigDecodeError(path, err)
	}

	if err := c.decodeDB(doc); err != nil {
		var decodeErr *entryDecodeError
		if errors.As(err, &decodeErr) {
			return wrapConfigDecodeError(path, decodeErr.err)
		}

		return fmt.Errorf("invalid configuration file %s: %w", path, err)
	}

	return nil
}

// decodeDB reads options.db: into o.Postgres or o.MySQL, after refusing the keys a
// database was once written under, which decoding alone would drop without a word.
func (o *Options) decodeDB(doc *yaml.Node) error {
	root := doc
	if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
		root = doc.Content[0]
	}

	_, options := mappingEntry(root, "options")

	if err := refuseDatabaseKeys(root, options); err != nil {
		return err
	}

	_, block := mappingEntry(options, dbKey)
	if block == nil {
		return nil
	}

	entry, err := dbTargetEntry(block)
	if err != nil {
		return err
	}

	engine, err := entryEngine(entry)
	if err != nil {
		return err
	}

	switch engine {
	case EnginePostgres:
		o.Postgres, err = decodeEntry[Postgres](engine, entry)

	case EngineMySQL:
		o.MySQL, err = decodeEntry[MySQL](engine, entry)
	}

	return err
}

// refuseDatabaseKeys refuses a database written anywhere but options.db: the per-engine
// blocks db: replaced, a databases: list, and a db: block at the top level.
func refuseDatabaseKeys(root, options *yaml.Node) error {
	places := []struct {
		prefix string
		node   *yaml.Node
	}{{"", root}, {"options.", options}}

	for _, place := range places {
		for _, engine := range engines {
			if key, _ := mappingEntry(place.node, engine); key != nil {
				return fmt.Errorf("%s%s (line %d) is not a key the configuration file takes - write the "+
					"target under options: as db:, with engine: %s beside its other keys",
					place.prefix, engine, key.Line, engine)
			}
		}

		if key, _ := mappingEntry(place.node, "databases"); key != nil {
			return fmt.Errorf("%sdatabases (line %d) is not a key the configuration file takes - write the "+
				"database under options: as db:, a list of one target starting with - id: <a name for this target>",
				place.prefix, key.Line)
		}
	}

	if key, _ := mappingEntry(root, dbKey); key != nil {
		return fmt.Errorf("db (line %d) is at the top level of the configuration file - move it under options",
			key.Line)
	}

	return nil
}

// dbTargetEntry is the block's one entry; any other shape is refused with what to write.
func dbTargetEntry(block *yaml.Node) (*yaml.Node, error) {
	block = unaliased(block)

	const firstEntry = "starting with - id: <a name for this target>"

	switch {
	case block.Kind == yaml.ScalarNode && block.ShortTag() == "!!null":
		return nil, fmt.Errorf("db: lists no target - it takes one entry, %s", firstEntry)

	case block.Kind != yaml.SequenceNode:
		return nil, fmt.Errorf("db: (line %d) is a list of targets - write the target as its one entry, %s",
			block.Line, firstEntry)

	case len(block.Content) == 0:
		return nil, fmt.Errorf("db: lists no target - it takes one entry, %s", firstEntry)

	case len(block.Content) > 1:
		described := make([]string, 0, len(block.Content))
		for _, entry := range block.Content {
			described = append(described, describeEntry(entry))
		}

		return nil, fmt.Errorf("db: lists %d targets (%s) - a run captures one; write a configuration file "+
			"for each database and run the agent once for each", len(block.Content), strings.Join(described, ", "))
	}

	entry := unaliased(block.Content[0])
	if entry.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("db: (line %d) holds a %s, not a target - write its one entry as keys, %s",
			entry.Line, entry.ShortTag(), firstEntry)
	}

	return entry, nil
}

// describeEntry names an entry in a refusal as id: engine, so a reader can tell which is which.
func describeEntry(entry *yaml.Node) string {
	value := func(name string) string {
		if _, v := mappingEntry(entry, name); v != nil && unaliased(v).Kind == yaml.ScalarNode && v.Value != "" {
			return unaliased(v).Value
		}

		return "no " + name
	}

	return value("id") + ": " + value("engine")
}

// entryEngine is the entry's engine: value, which decides every other key it takes.
func entryEngine(entry *yaml.Node) (string, error) {
	_, value := mappingEntry(entry, "engine")
	if value == nil {
		return "", errors.New("db.engine is required - the database this target runs: " +
			strings.Join(engines, " or "))
	}

	value = unaliased(value)
	engine := strings.ToLower(strings.TrimSpace(value.Value))

	switch {
	case value.Kind != yaml.ScalarNode || value.ShortTag() == "!!null" || engine == "":
		return "", fmt.Errorf("db.engine (line %d) names no engine - write %s", value.Line,
			strings.Join(engines, " or "))

	case !slices.Contains(engines, engine):
		return "", fmt.Errorf("db.engine %q (line %d) is not an engine this agent captures - it captures %s",
			value.Value, value.Line, strings.Join(engines, " and "))
	}

	return engine, nil
}

// decodeEntry refuses a key the engine does not take, with its line, then decodes the entry.
func decodeEntry[T any](engine string, entry *yaml.Node) (*T, error) {
	var decoded dbEntry[T]

	if errs := unknownKeys(dbKey, "a "+engine+" target", entry, reflect.TypeOf(decoded)); len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	if err := entry.Decode(&decoded); err != nil {
		return nil, &entryDecodeError{err: err}
	}

	return &decoded.Target, nil
}

// DBTargetConfigured reports whether a database target is configured.
func (o *Options) DBTargetConfigured() bool {
	return o.Postgres.IsConfigured() || o.MySQL.IsConfigured()
}

// DBEngine is the configured target's engine, empty when there is none.
func (o *Options) DBEngine() string {
	switch {
	case o.Postgres.IsConfigured():
		return EnginePostgres

	case o.MySQL.IsConfigured():
		return EngineMySQL
	}

	return ""
}

// DBTargetID is the configured target's id, empty when there is none.
func (o *Options) DBTargetID() string {
	switch {
	case o.Postgres.IsConfigured():
		return o.Postgres.ID

	case o.MySQL.IsConfigured():
		return o.MySQL.ID
	}

	return ""
}

// dbTargetString is the configured target for EffectiveFlags, password redacted; empty when none.
func (o *Options) dbTargetString() string {
	switch {
	case o.Postgres.IsConfigured():
		return "engine=" + EnginePostgres + " " + o.Postgres.String()

	case o.MySQL.IsConfigured():
		return "engine=" + EngineMySQL + " " + o.MySQL.String()
	}

	return ""
}
