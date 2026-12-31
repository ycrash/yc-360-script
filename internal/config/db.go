package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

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

// documentOptions returns a -c document's top-level mapping and its options: value, nil
// when it has none.
func documentOptions(doc *yaml.Node) (root, options *yaml.Node) {
	root = doc
	if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
		root = doc.Content[0]
	}

	_, options = mappingEntry(root, "options")

	return root, options
}

// hasDBBlock reports whether a -c document has a db: block under options:.
func hasDBBlock(doc *yaml.Node) bool {
	_, options := documentOptions(doc)
	key, _ := mappingEntry(options, dbKey)

	return key != nil
}

// decodeDB reads options.db: into o.Postgres or o.MySQL, after refusing the keys a
// database was once written under, which decoding alone would drop without a word.
func (o *Options) decodeDB(doc *yaml.Node) error {
	root, options := documentOptions(doc)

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
					"target under options: as db:, a list of one target: - id: <a name for this target>, "+
					"then engine: %s and its other keys beside it",
					place.prefix, engine, key.Line, engine)
			}
		}

		if key, _ := mappingEntry(place.node, "databases"); key != nil {
			return fmt.Errorf("%sdatabases (line %d) is not a key the configuration file takes - write the "+
				"database under options: as db:, a list of one target: - id: <a name for this target>, "+
				"then engine: %s and its other keys beside it",
				place.prefix, key.Line, strings.Join(engines, " or "))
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

	case block.Kind == yaml.MappingNode:
		return nil, fmt.Errorf("db: (line %d) holds one target written as keys, but db: is a list - "+
			"write it as its one entry, %s", block.Line, firstEntry)

	case block.Kind != yaml.SequenceNode:
		return nil, fmt.Errorf("db: (line %d) holds %s, but db: is a list - write the target as its one entry, %s",
			block.Line, describeValue(block), firstEntry)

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
		return nil, fmt.Errorf("db: (line %d) holds %s, not a target - write its one entry as keys, %s",
			entry.Line, describeValue(entry), firstEntry)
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
		return "", fmt.Errorf("db.engine %q (line %d) is not an engine this agent captures - %s",
			value.Value, value.Line, engineAdvice(engine))
	}

	return engine, nil
}

// engineAliases are values near an engine's name, each with the engine to write for it.
var engineAliases = map[string]string{
	"postgresql": EnginePostgres,
	"postgre":    EnginePostgres,
	"pgsql":      EnginePostgres,
	"pg":         EnginePostgres,
}

// engineAdvice says what to write in place of an engine value this agent does not take.
func engineAdvice(engine string) string {
	if near, ok := engineAliases[engine]; ok {
		return "write engine: " + near
	}

	return "it captures " + strings.Join(engines, " and ") + " - write engine: " +
		strings.Join(engines, " or engine: ")
}

// describeValue says what kind of value a node holds, for a refusal that found another kind.
func describeValue(node *yaml.Node) string {
	node = unaliased(node)

	switch node.Kind {
	case yaml.MappingNode:
		return "a block of keys"

	case yaml.SequenceNode:
		return "a list"
	}

	switch node.ShortTag() {
	case "!!null":
		return "an empty value"

	case "!!int", "!!float":
		return "a number"

	case "!!bool":
		return "true or false"
	}

	return "a text value"
}

// decodeEntry refuses a key the engine does not take, with its line, then decodes the entry.
func decodeEntry[T any](engine string, entry *yaml.Node) (*T, error) {
	var decoded dbEntry[T]

	typ := reflect.TypeOf(decoded)

	errs := unknownKeys(dbKey, "a "+engine+" target", entry, typ)
	errs = append(errs, valueTypeErrors(dbKey, entry, typ)...)

	if len(errs) > 0 {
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

// DBTargetInfo is the configured database target as a console line names it.
type DBTargetInfo struct {
	// Engine is the engine's name for a person: PostgreSQL or MySQL.
	Engine string
	ID     string
	// Address is host:port.
	Address string
	// CaptureDuration is how long a full capture lasts, after validation.
	CaptureDuration time.Duration
}

// DBTarget describes the configured target; false when there is none.
func (o *Options) DBTarget() (DBTargetInfo, bool) {
	var (
		engine string
		target *DBTarget
	)

	switch {
	case o.Postgres.IsConfigured():
		engine, target = "PostgreSQL", &o.Postgres.DBTarget

	case o.MySQL.IsConfigured():
		engine, target = "MySQL", &o.MySQL.DBTarget

	default:
		return DBTargetInfo{}, false
	}

	info := DBTargetInfo{
		Engine:  engine,
		ID:      target.ID,
		Address: net.JoinHostPort(target.Host, strconv.Itoa(target.Port)),
	}
	if target.CaptureDuration != nil {
		info.CaptureDuration = target.CaptureDuration.Duration()
	}

	return info, true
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

// yamlBooleans are the words the decoder reads as true or false in a bool key besides the
// plain true and false.
var yamlBooleans = []string{"y", "yes", "on", "n", "no", "off"}

// valueTypeErrors names each key of node whose value is not the kind its field takes, so a
// refusal says which key and what to write instead of showing the decoder's type names.
func valueTypeErrors(path string, node *yaml.Node, typ reflect.Type) []error {
	node = unaliased(node)
	if node.Kind != yaml.MappingNode {
		return nil
	}

	_, fields := yamlFields(typ)

	var errs []error

	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], unaliased(node.Content[i+1])

		if key.Value == "<<" && key.ShortTag() == "!!merge" {
			merged := []*yaml.Node{value}
			if value.Kind == yaml.SequenceNode {
				merged = value.Content
			}

			for _, m := range merged {
				errs = append(errs, valueTypeErrors(path, m, typ)...)
			}

			continue
		}

		field, ok := fields[key.Value]
		if !ok || (value.Kind == yaml.ScalarNode && value.ShortTag() == "!!null") {
			continue
		}

		name := path + "." + key.Value

		if want, ok := wantedValue(field, value); !ok {
			errs = append(errs, fmt.Errorf("%s (line %d) must be %s, found %s",
				name, key.Line, want, foundValue(value)))

			continue
		}

		if field.Kind() == reflect.Struct {
			errs = append(errs, valueTypeErrors(name, value, field)...)
		}
	}

	return errs
}

// wantedValue is what a key of type field takes, and whether value is that.
func wantedValue(field reflect.Type, value *yaml.Node) (want string, ok bool) {
	scalar := value.Kind == yaml.ScalarNode

	switch {
	case field == reflect.TypeOf(Duration(0)):
		_, err := time.ParseDuration(value.Value)

		return "a length of time such as 2m, 30s or 1h30m", scalar && err == nil

	case field.Kind() == reflect.Struct:
		names, _ := yamlFields(field)

		return "a block of keys (" + strings.Join(names, ", ") + ")", value.Kind == yaml.MappingNode

	case field.Kind() == reflect.Slice:
		return "a list", value.Kind == yaml.SequenceNode

	case field.Kind() == reflect.Bool:
		isBool := value.ShortTag() == "!!bool" ||
			slices.Contains(yamlBooleans, strings.ToLower(value.Value))

		return "true or false", scalar && isBool

	case field.Kind() >= reflect.Int && field.Kind() <= reflect.Int64:
		return "a whole number", scalar && isWholeNumber(value)

	case field.Kind() == reflect.String:
		return "text", scalar
	}

	return "", true
}

// isWholeNumber reports whether a scalar reads as an integer, a float with no fraction included.
func isWholeNumber(value *yaml.Node) bool {
	switch value.ShortTag() {
	case "!!int":
		return true

	case "!!float":
		f, err := strconv.ParseFloat(value.Value, 64)

		return err == nil && f == math.Trunc(f)
	}

	return false
}

// foundValue shows the value a refusal found: a text in quotes, another scalar as written.
func foundValue(value *yaml.Node) string {
	if value.Kind == yaml.ScalarNode && value.ShortTag() == "!!str" {
		return strconv.Quote(value.Value)
	}

	if value.Kind == yaml.ScalarNode {
		return value.Value
	}

	return describeValue(value)
}
