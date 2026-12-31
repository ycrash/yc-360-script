package postgres

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"yc-agent/internal/capture/dbcore"
)

// measured on postgres:18, 2026-09-27, one session per event, with log_destination set to
// stderr,csvlog,jsonlog so the three files hold the same events.
const (
	measuredUniqueViolation = "2026-09-27 01:49:46.564 UTC [12395] ERROR:  duplicate key value violates unique constraint \"yc_errs_orders_pkey\"\n" +
		"2026-09-27 01:49:46.564 UTC [12395] DETAIL:  Key (id)=(4021) already exists.\n" +
		"2026-09-27 01:49:46.564 UTC [12395] STATEMENT:  INSERT INTO yc_errs_orders (id, status) VALUES (4021, 'pending');\n"

	measuredWarning = "2026-09-27 01:49:46.565 UTC [12395] WARNING:  yc-360 errors matcher sample warning\n" +
		"2026-09-27 01:49:46.565 UTC [12395] CONTEXT:  PL/pgSQL function inline_code_block line 1 at RAISE\n"

	measuredTimeoutBeside = "2026-09-27 01:49:46.870 UTC [12395] ERROR:  canceling statement due to statement timeout\n" +
		"2026-09-27 01:49:46.870 UTC [12395] STATEMENT:  SELECT pg_sleep(2);\n"

	measuredMissingDatabase = "2026-09-27 01:49:46.933 UTC [12402] FATAL:  database \"yc_no_such_database\" does not exist\n"

	measuredUserCancel = "2026-09-27 01:50:00.075 UTC [12463] ERROR:  canceling statement due to user request\n" +
		"2026-09-27 01:50:00.075 UTC [12463] STATEMENT:  SELECT pg_sleep(5)\n"

	measuredNowait = "2026-09-27 01:50:01.159 UTC [12492] ERROR:  could not obtain lock on row in relation \"yc_errs_lock\"\n" +
		"2026-09-27 01:50:01.159 UTC [12492] STATEMENT:  SELECT id FROM yc_errs_lock WHERE id = 1 FOR UPDATE NOWAIT\n"

	measuredReload = "2026-09-27 01:50:03.232 UTC [1] LOG:  received SIGHUP, reloading configuration files\n" +
		"2026-09-27 01:50:03.232 UTC [1] LOG:  parameter \"log_destination\" removed from configuration file, reset to default\n"
)

const (
	measuredUniqueViolationCSV = `2026-09-27 01:49:46.564 UTC,"postgres","postgres",12395,"[local]",6ab8763a.306b,1,"INSERT",2026-09-27 01:49:46 UTC,21/620,2077,ERROR,23505,"duplicate key value violates unique constraint ""yc_errs_orders_pkey""","Key (id)=(4021) already exists.",,,,,"INSERT INTO yc_errs_orders (id, status) VALUES (4021, 'pending');",,,"psql","client backend",,8939275448745717619` + "\n"

	measuredWarningCSV = `2026-09-27 01:49:46.565 UTC,"postgres","postgres",12395,"[local]",6ab8763a.306b,2,"DO",2026-09-27 01:49:46 UTC,21/621,0,WARNING,01000,"yc-360 errors matcher sample warning",,,,,"PL/pgSQL function inline_code_block line 1 at RAISE",,,,"psql","client backend",,6083687453455777963` + "\n"

	measuredTimeoutBesideCSV = `2026-09-27 01:49:46.870 UTC,"postgres","postgres",12395,"[local]",6ab8763a.306b,3,"SELECT",2026-09-27 01:49:46 UTC,21/623,0,ERROR,57014,"canceling statement due to statement timeout",,,,,,"SELECT pg_sleep(2);",,,"psql","client backend",,-8886085649470066503` + "\n"

	measuredMissingDatabaseCSV = `2026-09-27 01:49:46.933 UTC,"postgres","yc_no_such_database",12402,"[local]",6ab8763a.3072,1,"startup",2026-09-27 01:49:46 UTC,24/444,0,FATAL,3D000,"database ""yc_no_such_database"" does not exist",,,,,,,,,"","client backend",,0` + "\n"

	measuredUserCancelCSV = `2026-09-27 01:50:00.075 UTC,"postgres","postgres",12463,"[local]",6ab87647.30af,1,"SELECT",2026-09-27 01:49:59 UTC,12/718,0,ERROR,57014,"canceling statement due to user request",,,,,,"SELECT pg_sleep(5)",,,"yc_errs_cancel","client backend",,-8886085649470066503` + "\n"

	measuredNowaitCSV = `2026-09-27 01:50:01.159 UTC,"postgres","postgres",12492,"[local]",6ab87649.30cc,1,"SELECT",2026-09-27 01:50:01 UTC,53/414,0,ERROR,55P03,"could not obtain lock on row in relation ""yc_errs_lock""",,,,,,"SELECT id FROM yc_errs_lock WHERE id = 1 FOR UPDATE NOWAIT",,,"psql","client backend",,1217037425451197254` + "\n"

	measuredReloadCSV = `2026-09-27 01:50:03.232 UTC,,,1,,6ab73ece.1,50,,2026-09-26 03:41:02 UTC,,0,LOG,00000,"received SIGHUP, reloading configuration files",,,,,,,,,"","postmaster",,0` + "\n"
)

const (
	measuredUniqueViolationJSON = `{"timestamp":"2026-09-27 01:49:46.564 UTC","user":"postgres","dbname":"postgres","pid":12395,"remote_host":"[local]","session_id":"6ab8763a.306b","line_num":1,"ps":"INSERT","session_start":"2026-09-27 01:49:46 UTC","vxid":"21/620","txid":2077,"error_severity":"ERROR","state_code":"23505","message":"duplicate key value violates unique constraint \"yc_errs_orders_pkey\"","detail":"Key (id)=(4021) already exists.","statement":"INSERT INTO yc_errs_orders (id, status) VALUES (4021, 'pending');","application_name":"psql","backend_type":"client backend","query_id":8939275448745717619}` + "\n"

	measuredWarningJSON = `{"timestamp":"2026-09-27 01:49:46.565 UTC","user":"postgres","dbname":"postgres","pid":12395,"remote_host":"[local]","session_id":"6ab8763a.306b","line_num":2,"ps":"DO","session_start":"2026-09-27 01:49:46 UTC","vxid":"21/621","txid":0,"error_severity":"WARNING","state_code":"01000","message":"yc-360 errors matcher sample warning","context":"PL/pgSQL function inline_code_block line 1 at RAISE","application_name":"psql","backend_type":"client backend","query_id":6083687453455777963}` + "\n"

	measuredTimeoutBesideJSON = `{"timestamp":"2026-09-27 01:49:46.870 UTC","user":"postgres","dbname":"postgres","pid":12395,"remote_host":"[local]","session_id":"6ab8763a.306b","line_num":3,"ps":"SELECT","session_start":"2026-09-27 01:49:46 UTC","vxid":"21/623","txid":0,"error_severity":"ERROR","state_code":"57014","message":"canceling statement due to statement timeout","statement":"SELECT pg_sleep(2);","application_name":"psql","backend_type":"client backend","query_id":-8886085649470066503}` + "\n"

	measuredMissingDatabaseJSON = `{"timestamp":"2026-09-27 01:49:46.933 UTC","user":"postgres","dbname":"yc_no_such_database","pid":12402,"remote_host":"[local]","session_id":"6ab8763a.3072","line_num":1,"ps":"startup","session_start":"2026-09-27 01:49:46 UTC","vxid":"24/444","txid":0,"error_severity":"FATAL","state_code":"3D000","message":"database \"yc_no_such_database\" does not exist","backend_type":"client backend","query_id":0}` + "\n"

	measuredUserCancelJSON = `{"timestamp":"2026-09-27 01:50:00.075 UTC","user":"postgres","dbname":"postgres","pid":12463,"remote_host":"[local]","session_id":"6ab87647.30af","line_num":1,"ps":"SELECT","session_start":"2026-09-27 01:49:59 UTC","vxid":"12/718","txid":0,"error_severity":"ERROR","state_code":"57014","message":"canceling statement due to user request","statement":"SELECT pg_sleep(5)","application_name":"yc_errs_cancel","backend_type":"client backend","query_id":-8886085649470066503}` + "\n"

	measuredNowaitJSON = `{"timestamp":"2026-09-27 01:50:01.159 UTC","user":"postgres","dbname":"postgres","pid":12492,"remote_host":"[local]","session_id":"6ab87649.30cc","line_num":1,"ps":"SELECT","session_start":"2026-09-27 01:50:01 UTC","vxid":"53/414","txid":0,"error_severity":"ERROR","state_code":"55P03","message":"could not obtain lock on row in relation \"yc_errs_lock\"","statement":"SELECT id FROM yc_errs_lock WHERE id = 1 FOR UPDATE NOWAIT","application_name":"psql","backend_type":"client backend","query_id":1217037425451197254}` + "\n"

	measuredReloadJSON = `{"timestamp":"2026-09-27 01:50:03.232 UTC","pid":1,"session_id":"6ab73ece.1","line_num":50,"session_start":"2026-09-26 03:41:02 UTC","txid":0,"error_severity":"LOG","message":"received SIGHUP, reloading configuration files","backend_type":"postmaster","query_id":0}` + "\n"
)

// measured on postgres:18, 2026-09-27, one database, with log_destination set to
// stderr,csvlog,jsonlog: errors that quote values in every field that can, each of
// the known shapes once, and an application's own RAISE. The values all say "secret".
const (
	measuredValueErrors = "2026-09-27 04:35:12.093 UTC [52514] ERROR:  duplicate key value violates unique constraint \"p_pkey\"\n" +
		"2026-09-27 04:35:12.093 UTC [52514] DETAIL:  Key (id)=(1) already exists.\n" +
		"2026-09-27 04:35:12.093 UTC [52514] STATEMENT:  INSERT INTO p VALUES (1);\n" +
		"2026-09-27 04:35:12.094 UTC [52514] ERROR:  insert or update on table \"c\" violates foreign key constraint \"c_pid_fkey\"\n" +
		"2026-09-27 04:35:12.094 UTC [52514] DETAIL:  Key (pid)=(99) is not present in table \"p\".\n" +
		"2026-09-27 04:35:12.094 UTC [52514] STATEMENT:  INSERT INTO c VALUES (1, 99, 'fk secret', 5);\n" +
		"2026-09-27 04:35:12.094 UTC [52514] ERROR:  new row for relation \"c\" violates check constraint \"c_amount_check\"\n" +
		"2026-09-27 04:35:12.094 UTC [52514] DETAIL:  Failing row contains (2, 1, check secret, -5).\n" +
		"2026-09-27 04:35:12.094 UTC [52514] STATEMENT:  INSERT INTO c VALUES (2, 1, 'check secret', -5);\n" +
		"2026-09-27 04:35:12.094 UTC [52514] ERROR:  null value in column \"note\" of relation \"c\" violates not-null constraint\n" +
		"2026-09-27 04:35:12.094 UTC [52514] DETAIL:  Failing row contains (3, 1, null, 5).\n" +
		"2026-09-27 04:35:12.094 UTC [52514] STATEMENT:  INSERT INTO c VALUES (3, 1, NULL, 5);\n" +
		"2026-09-27 04:35:12.094 UTC [52514] ERROR:  invalid input syntax for type integer: \"abc secret\" at character 8\n" +
		"2026-09-27 04:35:12.094 UTC [52514] STATEMENT:  SELECT 'abc secret'::int;\n" +
		"2026-09-27 04:35:12.094 UTC [52514] ERROR:  invalid input syntax for type json at character 8\n" +
		"2026-09-27 04:35:12.094 UTC [52514] DETAIL:  Token \"secret\" is invalid.\n" +
		"2026-09-27 04:35:12.094 UTC [52514] CONTEXT:  JSON data, line 1: {\"card\": 4111 secret...\n" +
		"2026-09-27 04:35:12.094 UTC [52514] STATEMENT:  SELECT '{\"card\": 4111 secret}'::json;\n" +
		"2026-09-27 04:35:12.094 UTC [52514] ERROR:  invalid input syntax for type integer: \"multi line secret\" at character 13\n" +
		"2026-09-27 04:35:12.094 UTC [52514] STATEMENT:  SELECT 1,\n" +
		"\t  'multi line secret'::int;\n" +
		"2026-09-27 04:35:12.095 UTC [52514] ERROR:  customer 12345 over limit\n" +
		"2026-09-27 04:35:12.095 UTC [52514] DETAIL:  balance 99.50\n" +
		"2026-09-27 04:35:12.095 UTC [52514] HINT:  call 555-0100\n" +
		"2026-09-27 04:35:12.095 UTC [52514] CONTEXT:  PL/pgSQL function inline_code_block line 1 at RAISE\n" +
		"2026-09-27 04:35:12.095 UTC [52514] STATEMENT:  DO $$ BEGIN RAISE EXCEPTION 'customer % over limit', 12345 USING DETAIL = 'balance 99.50', HINT = 'call 555-0100'; END $$;\n" +
		"2026-09-27 04:35:12.095 UTC [52514] ERROR:  syntax error at or near \"SELEC\" at character 1\n" +
		"2026-09-27 04:35:12.095 UTC [52514] QUERY:  SELEC 'exec secret'\n" +
		"2026-09-27 04:35:12.095 UTC [52514] CONTEXT:  PL/pgSQL function inline_code_block line 1 at EXECUTE\n" +
		"2026-09-27 04:35:12.095 UTC [52514] STATEMENT:  DO $$ BEGIN EXECUTE 'SELEC ''exec secret'''; END $$;\n" +
		"2026-09-27 04:35:12.095 UTC [52514] ERROR:  duplicate key value violates unique constraint \"p_pkey\"\n" +
		"2026-09-27 04:35:12.095 UTC [52514] DETAIL:  Key (id)=(1) already exists.\n" +
		"2026-09-27 04:35:12.095 UTC [52514] CONTEXT:  SQL statement \"INSERT INTO p VALUES (1)\"\n" +
		"\tPL/pgSQL function inline_code_block line 1 at SQL statement\n" +
		"2026-09-27 04:35:12.095 UTC [52514] STATEMENT:  DO $$ BEGIN INSERT INTO p VALUES (1); END $$;\n" +
		"2026-09-27 04:35:12.095 UTC [52514] ERROR:  23505: duplicate key value violates unique constraint \"p_pkey\"\n" +
		"2026-09-27 04:35:12.095 UTC [52514] DETAIL:  Key (id)=(1) already exists.\n" +
		"2026-09-27 04:35:12.095 UTC [52514] LOCATION:  _bt_check_unique, nbtinsert.c:666\n" +
		"2026-09-27 04:35:12.095 UTC [52514] STATEMENT:  INSERT INTO p VALUES (1);\n" +
		"2026-09-27 04:35:12.178 UTC [52521] ERROR:  invalid input syntax for type integer: \"x secret\"\n" +
		"2026-09-27 04:35:12.178 UTC [52521] CONTEXT:  COPY c, line 2, column id: \"x secret\"\n" +
		"2026-09-27 04:35:12.178 UTC [52521] STATEMENT:  COPY c FROM stdin\n" +
		"2026-09-27 04:35:12.232 UTC [52536] ERROR:  new row for relation \"c\" violates check constraint \"c_amount_check\"\n" +
		"2026-09-27 04:35:12.232 UTC [52536] DETAIL:  Failing row contains (11, 1, bad, -7).\n" +
		"2026-09-27 04:35:12.232 UTC [52536] CONTEXT:  COPY c, line 2: \"11\t1\tbad\t-7\"\n" +
		"2026-09-27 04:35:12.232 UTC [52536] STATEMENT:  COPY c FROM stdin\n" +
		"2026-09-27 04:35:12.299 UTC [52543] ERROR:  invalid input syntax for type integer: \"bind secret\"\n" +
		"2026-09-27 04:35:12.299 UTC [52543] CONTEXT:  unnamed portal parameter $1 = 'bind secret'\n" +
		"2026-09-27 04:35:12.299 UTC [52543] STATEMENT:  SELECT $1::int \n" +
		"2026-09-27 04:35:12.300 UTC [52543] ERROR:  division by zero\n" +
		"2026-09-27 04:35:12.300 UTC [52543] CONTEXT:  unnamed portal with parameters: $1 = '5', $2 = 'param secret'\n" +
		"2026-09-27 04:35:12.300 UTC [52543] STATEMENT:  SELECT 1 / ($1::int - 5), $2::text \n"

	measuredValueErrorsCSV = `2026-09-27 04:35:12.093 UTC,"postgres","yc_redact_measure",52514,"[local]",6ab89d00.cd22,1,"INSERT",2026-09-27 04:35:12 UTC,84/1010,2525,ERROR,23505,"duplicate key value violates unique constraint ""p_pkey""","Key (id)=(1) already exists.",,,,,"INSERT INTO p VALUES (1);",,,"psql","client backend",,4678092893242982148` + "\n" +
		`2026-09-27 04:35:12.094 UTC,"postgres","yc_redact_measure",52514,"[local]",6ab89d00.cd22,2,"INSERT",2026-09-27 04:35:12 UTC,84/1011,2526,ERROR,23503,"insert or update on table ""c"" violates foreign key constraint ""c_pid_fkey""","Key (pid)=(99) is not present in table ""p"".",,,,,"INSERT INTO c VALUES (1, 99, 'fk secret', 5);",,,"psql","client backend",,4086326952067363150` + "\n" +
		`2026-09-27 04:35:12.094 UTC,"postgres","yc_redact_measure",52514,"[local]",6ab89d00.cd22,3,"INSERT",2026-09-27 04:35:12 UTC,84/1012,0,ERROR,23514,"new row for relation ""c"" violates check constraint ""c_amount_check""","Failing row contains (2, 1, check secret, -5).",,,,,"INSERT INTO c VALUES (2, 1, 'check secret', -5);",,,"psql","client backend",,4086326952067363150` + "\n" +
		`2026-09-27 04:35:12.094 UTC,"postgres","yc_redact_measure",52514,"[local]",6ab89d00.cd22,4,"INSERT",2026-09-27 04:35:12 UTC,84/1013,0,ERROR,23502,"null value in column ""note"" of relation ""c"" violates not-null constraint","Failing row contains (3, 1, null, 5).",,,,,"INSERT INTO c VALUES (3, 1, NULL, 5);",,,"psql","client backend",,4086326952067363150` + "\n" +
		`2026-09-27 04:35:12.094 UTC,"postgres","yc_redact_measure",52514,"[local]",6ab89d00.cd22,5,"SELECT",2026-09-27 04:35:12 UTC,84/1014,0,ERROR,22P02,"invalid input syntax for type integer: ""abc secret""",,,,,,"SELECT 'abc secret'::int;",8,,"psql","client backend",,0` + "\n" +
		`2026-09-27 04:35:12.094 UTC,"postgres","yc_redact_measure",52514,"[local]",6ab89d00.cd22,6,"SELECT",2026-09-27 04:35:12 UTC,84/1015,0,ERROR,22P02,"invalid input syntax for type json","Token ""secret"" is invalid.",,,,"JSON data, line 1: {""card"": 4111 secret...","SELECT '{""card"": 4111 secret}'::json;",8,,"psql","client backend",,0` + "\n" +
		`2026-09-27 04:35:12.094 UTC,"postgres","yc_redact_measure",52514,"[local]",6ab89d00.cd22,7,"SELECT",2026-09-27 04:35:12 UTC,84/1016,0,ERROR,22P02,"invalid input syntax for type integer: ""multi line secret""",,,,,,"SELECT 1,
  'multi line secret'::int;",13,,"psql","client backend",,0` + "\n" +
		`2026-09-27 04:35:12.095 UTC,"postgres","yc_redact_measure",52514,"[local]",6ab89d00.cd22,8,"DO",2026-09-27 04:35:12 UTC,84/1017,0,ERROR,P0001,"customer 12345 over limit","balance 99.50","call 555-0100",,,"PL/pgSQL function inline_code_block line 1 at RAISE","DO $$ BEGIN RAISE EXCEPTION 'customer % over limit', 12345 USING DETAIL = 'balance 99.50', HINT = 'call 555-0100'; END $$;",,,"psql","client backend",,5542336743836019324` + "\n" +
		`2026-09-27 04:35:12.095 UTC,"postgres","yc_redact_measure",52514,"[local]",6ab89d00.cd22,9,"DO",2026-09-27 04:35:12 UTC,84/1018,0,ERROR,42601,"syntax error at or near ""SELEC""",,,"SELEC 'exec secret'",1,"PL/pgSQL function inline_code_block line 1 at EXECUTE","DO $$ BEGIN EXECUTE 'SELEC ''exec secret'''; END $$;",,,"psql","client backend",,6375509697466515017` + "\n" +
		`2026-09-27 04:35:12.095 UTC,"postgres","yc_redact_measure",52514,"[local]",6ab89d00.cd22,10,"DO",2026-09-27 04:35:12 UTC,84/1019,2527,ERROR,23505,"duplicate key value violates unique constraint ""p_pkey""","Key (id)=(1) already exists.",,,,"SQL statement ""INSERT INTO p VALUES (1)""
PL/pgSQL function inline_code_block line 1 at SQL statement","DO $$ BEGIN INSERT INTO p VALUES (1); END $$;",,,"psql","client backend",,3123051761372624745` + "\n" +
		`2026-09-27 04:35:12.095 UTC,"postgres","yc_redact_measure",52514,"[local]",6ab89d00.cd22,11,"INSERT",2026-09-27 04:35:12 UTC,84/1021,2528,ERROR,23505,"duplicate key value violates unique constraint ""p_pkey""","Key (id)=(1) already exists.",,,,,"INSERT INTO p VALUES (1);",,"_bt_check_unique, nbtinsert.c:666","psql","client backend",,4678092893242982148` + "\n" +
		`2026-09-27 04:35:12.178 UTC,"postgres","yc_redact_measure",52521,"[local]",6ab89d00.cd29,1,"COPY",2026-09-27 04:35:12 UTC,1/532,0,ERROR,22P02,"invalid input syntax for type integer: ""x secret""",,,,,"COPY c, line 2, column id: ""x secret""","COPY c FROM stdin",,,"psql","client backend",,4886255104157021466` + "\n" +
		`2026-09-27 04:35:12.232 UTC,"postgres","yc_redact_measure",52536,"[local]",6ab89d00.cd38,1,"COPY",2026-09-27 04:35:12 UTC,95/557,0,ERROR,23514,"new row for relation ""c"" violates check constraint ""c_amount_check""","Failing row contains (11, 1, bad, -7).",,,,"COPY c, line 2: ""11	1	bad	-7""","COPY c FROM stdin",,,"psql","client backend",,4886255104157021466` + "\n" +
		`2026-09-27 04:35:12.299 UTC,"postgres","yc_redact_measure",52543,"[local]",6ab89d00.cd3f,1,"BIND",2026-09-27 04:35:12 UTC,10/531,0,ERROR,22P02,"invalid input syntax for type integer: ""bind secret""",,,,,"unnamed portal parameter $1 = 'bind secret'","SELECT $1::int ",,,"psql","client backend",,7559284449764764609` + "\n" +
		`2026-09-27 04:35:12.300 UTC,"postgres","yc_redact_measure",52543,"[local]",6ab89d00.cd3f,2,"BIND",2026-09-27 04:35:12 UTC,10/532,0,ERROR,22012,"division by zero",,,,,"unnamed portal with parameters: $1 = '5', $2 = 'param secret'","SELECT 1 / ($1::int - 5), $2::text ",,,"psql","client backend",,6336613098166984710` + "\n"

	measuredValueErrorsJSON = `{"timestamp":"2026-09-27 04:35:12.093 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52514,"remote_host":"[local]","session_id":"6ab89d00.cd22","line_num":1,"ps":"INSERT","session_start":"2026-09-27 04:35:12 UTC","vxid":"84/1010","txid":2525,"error_severity":"ERROR","state_code":"23505","message":"duplicate key value violates unique constraint \"p_pkey\"","detail":"Key (id)=(1) already exists.","statement":"INSERT INTO p VALUES (1);","application_name":"psql","backend_type":"client backend","query_id":4678092893242982148}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.094 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52514,"remote_host":"[local]","session_id":"6ab89d00.cd22","line_num":2,"ps":"INSERT","session_start":"2026-09-27 04:35:12 UTC","vxid":"84/1011","txid":2526,"error_severity":"ERROR","state_code":"23503","message":"insert or update on table \"c\" violates foreign key constraint \"c_pid_fkey\"","detail":"Key (pid)=(99) is not present in table \"p\".","statement":"INSERT INTO c VALUES (1, 99, 'fk secret', 5);","application_name":"psql","backend_type":"client backend","query_id":4086326952067363150}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.094 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52514,"remote_host":"[local]","session_id":"6ab89d00.cd22","line_num":3,"ps":"INSERT","session_start":"2026-09-27 04:35:12 UTC","vxid":"84/1012","txid":0,"error_severity":"ERROR","state_code":"23514","message":"new row for relation \"c\" violates check constraint \"c_amount_check\"","detail":"Failing row contains (2, 1, check secret, -5).","statement":"INSERT INTO c VALUES (2, 1, 'check secret', -5);","application_name":"psql","backend_type":"client backend","query_id":4086326952067363150}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.094 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52514,"remote_host":"[local]","session_id":"6ab89d00.cd22","line_num":4,"ps":"INSERT","session_start":"2026-09-27 04:35:12 UTC","vxid":"84/1013","txid":0,"error_severity":"ERROR","state_code":"23502","message":"null value in column \"note\" of relation \"c\" violates not-null constraint","detail":"Failing row contains (3, 1, null, 5).","statement":"INSERT INTO c VALUES (3, 1, NULL, 5);","application_name":"psql","backend_type":"client backend","query_id":4086326952067363150}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.094 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52514,"remote_host":"[local]","session_id":"6ab89d00.cd22","line_num":5,"ps":"SELECT","session_start":"2026-09-27 04:35:12 UTC","vxid":"84/1014","txid":0,"error_severity":"ERROR","state_code":"22P02","message":"invalid input syntax for type integer: \"abc secret\"","statement":"SELECT 'abc secret'::int;","cursor_position":8,"application_name":"psql","backend_type":"client backend","query_id":0}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.094 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52514,"remote_host":"[local]","session_id":"6ab89d00.cd22","line_num":6,"ps":"SELECT","session_start":"2026-09-27 04:35:12 UTC","vxid":"84/1015","txid":0,"error_severity":"ERROR","state_code":"22P02","message":"invalid input syntax for type json","detail":"Token \"secret\" is invalid.","context":"JSON data, line 1: {\"card\": 4111 secret...","statement":"SELECT '{\"card\": 4111 secret}'::json;","cursor_position":8,"application_name":"psql","backend_type":"client backend","query_id":0}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.094 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52514,"remote_host":"[local]","session_id":"6ab89d00.cd22","line_num":7,"ps":"SELECT","session_start":"2026-09-27 04:35:12 UTC","vxid":"84/1016","txid":0,"error_severity":"ERROR","state_code":"22P02","message":"invalid input syntax for type integer: \"multi line secret\"","statement":"SELECT 1,\n  'multi line secret'::int;","cursor_position":13,"application_name":"psql","backend_type":"client backend","query_id":0}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.095 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52514,"remote_host":"[local]","session_id":"6ab89d00.cd22","line_num":8,"ps":"DO","session_start":"2026-09-27 04:35:12 UTC","vxid":"84/1017","txid":0,"error_severity":"ERROR","state_code":"P0001","message":"customer 12345 over limit","detail":"balance 99.50","hint":"call 555-0100","context":"PL/pgSQL function inline_code_block line 1 at RAISE","statement":"DO $$ BEGIN RAISE EXCEPTION 'customer % over limit', 12345 USING DETAIL = 'balance 99.50', HINT = 'call 555-0100'; END $$;","application_name":"psql","backend_type":"client backend","query_id":5542336743836019324}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.095 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52514,"remote_host":"[local]","session_id":"6ab89d00.cd22","line_num":9,"ps":"DO","session_start":"2026-09-27 04:35:12 UTC","vxid":"84/1018","txid":0,"error_severity":"ERROR","state_code":"42601","message":"syntax error at or near \"SELEC\"","internal_query":"SELEC 'exec secret'","internal_position":1,"context":"PL/pgSQL function inline_code_block line 1 at EXECUTE","statement":"DO $$ BEGIN EXECUTE 'SELEC ''exec secret'''; END $$;","application_name":"psql","backend_type":"client backend","query_id":6375509697466515017}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.095 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52514,"remote_host":"[local]","session_id":"6ab89d00.cd22","line_num":10,"ps":"DO","session_start":"2026-09-27 04:35:12 UTC","vxid":"84/1019","txid":2527,"error_severity":"ERROR","state_code":"23505","message":"duplicate key value violates unique constraint \"p_pkey\"","detail":"Key (id)=(1) already exists.","context":"SQL statement \"INSERT INTO p VALUES (1)\"\nPL/pgSQL function inline_code_block line 1 at SQL statement","statement":"DO $$ BEGIN INSERT INTO p VALUES (1); END $$;","application_name":"psql","backend_type":"client backend","query_id":3123051761372624745}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.095 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52514,"remote_host":"[local]","session_id":"6ab89d00.cd22","line_num":11,"ps":"INSERT","session_start":"2026-09-27 04:35:12 UTC","vxid":"84/1021","txid":2528,"error_severity":"ERROR","state_code":"23505","message":"duplicate key value violates unique constraint \"p_pkey\"","detail":"Key (id)=(1) already exists.","statement":"INSERT INTO p VALUES (1);","func_name":"_bt_check_unique","file_name":"nbtinsert.c","file_line_num":666,"application_name":"psql","backend_type":"client backend","query_id":4678092893242982148}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.178 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52521,"remote_host":"[local]","session_id":"6ab89d00.cd29","line_num":1,"ps":"COPY","session_start":"2026-09-27 04:35:12 UTC","vxid":"1/532","txid":0,"error_severity":"ERROR","state_code":"22P02","message":"invalid input syntax for type integer: \"x secret\"","context":"COPY c, line 2, column id: \"x secret\"","statement":"COPY c FROM stdin","application_name":"psql","backend_type":"client backend","query_id":4886255104157021466}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.232 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52536,"remote_host":"[local]","session_id":"6ab89d00.cd38","line_num":1,"ps":"COPY","session_start":"2026-09-27 04:35:12 UTC","vxid":"95/557","txid":0,"error_severity":"ERROR","state_code":"23514","message":"new row for relation \"c\" violates check constraint \"c_amount_check\"","detail":"Failing row contains (11, 1, bad, -7).","context":"COPY c, line 2: \"11\t1\tbad\t-7\"","statement":"COPY c FROM stdin","application_name":"psql","backend_type":"client backend","query_id":4886255104157021466}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.299 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52543,"remote_host":"[local]","session_id":"6ab89d00.cd3f","line_num":1,"ps":"BIND","session_start":"2026-09-27 04:35:12 UTC","vxid":"10/531","txid":0,"error_severity":"ERROR","state_code":"22P02","message":"invalid input syntax for type integer: \"bind secret\"","context":"unnamed portal parameter $1 = 'bind secret'","statement":"SELECT $1::int ","application_name":"psql","backend_type":"client backend","query_id":7559284449764764609}` + "\n" +
		`{"timestamp":"2026-09-27 04:35:12.300 UTC","user":"postgres","dbname":"yc_redact_measure","pid":52543,"remote_host":"[local]","session_id":"6ab89d00.cd3f","line_num":2,"ps":"BIND","session_start":"2026-09-27 04:35:12 UTC","vxid":"10/532","txid":0,"error_severity":"ERROR","state_code":"22012","message":"division by zero","context":"unnamed portal with parameters: $1 = '5', $2 = 'param secret'","statement":"SELECT 1 / ($1::int - 5), $2::text ","application_name":"psql","backend_type":"client backend","query_id":6336613098166984710}` + "\n"
)

// errorStream is the measured file in each format: what the errors tail takes, and all of it.
type errorStream struct {
	format logFormat
	log    string
	taken  string
}

func errorStreams() []errorStream {
	return []errorStream{
		{
			format: logFormatStderr,
			log: measuredUniqueViolation + measuredWarning + measuredTimeoutBeside + measuredMissingDatabase +
				measuredUserCancel + measuredNowait + measuredReload,
			taken: measuredUniqueViolation + measuredMissingDatabase + measuredUserCancel + measuredNowait,
		},
		{
			format: logFormatCSV,
			log: measuredUniqueViolationCSV + measuredWarningCSV + measuredTimeoutBesideCSV + measuredMissingDatabaseCSV +
				measuredUserCancelCSV + measuredNowaitCSV + measuredReloadCSV,
			taken: measuredUniqueViolationCSV + measuredMissingDatabaseCSV + measuredUserCancelCSV + measuredNowaitCSV,
		},
		{
			format: logFormatJSON,
			log: measuredUniqueViolationJSON + measuredWarningJSON + measuredTimeoutBesideJSON + measuredMissingDatabaseJSON +
				measuredUserCancelJSON + measuredNowaitJSON + measuredReloadJSON,
			taken: measuredUniqueViolationJSON + measuredMissingDatabaseJSON + measuredUserCancelJSON + measuredNowaitJSON,
		},
	}
}

// measuredGerman*: byte for byte from a postgres:17.12 container with lc_messages =
// de_DE.UTF-8, 2026-12-05. stderr: a wrong password's FATAL, then a deadlock, a
// statement timeout and a missing relation, logged at the German level FEHLER. csvlog
// and jsonlog: a unique violation in a DO block, the wrong password and the deadlock.
const (
	measuredGermanStderr = `2026-12-05 13:19:03.035 UTC [439] FATAL:  Passwort-Authentifizierung für Benutzer »postgres« fehlgeschlagen` + "\n" +
		`2026-12-05 13:19:03.035 UTC [439] DETAIL:  Verbindung stimmte mit Datei »/var/lib/postgresql/data/pg_hba.conf« Zeile 128 überein: »host all all all scram-sha-256«` + "\n" +
		`2026-12-05 13:19:05.111 UTC [452] FEHLER:  Verklemmung (Deadlock) entdeckt` + "\n" +
		`2026-12-05 13:19:05.111 UTC [452] DETAIL:  Prozess 452 wartet auf ShareLock-Sperre auf Transaktion 772; blockiert von Prozess 451.` + "\n" +
		"\t" + `Prozess 451 wartet auf ShareLock-Sperre auf Transaktion 771; blockiert von Prozess 452.` + "\n" +
		"\t" + `Prozess 452: UPDATE w22_dl SET v = v + 1 WHERE id = 2 AND 'deadlock secret' <> '';` + "\n" +
		"\t" + `Prozess 451: UPDATE w22_dl SET v = v + 1 WHERE id = 1 AND 'deadlock secret' <> '';` + "\n" +
		`2026-12-05 13:19:05.111 UTC [452] TIPP:  Einzelheiten zur Anfrage finden Sie im Serverlog.` + "\n" +
		`2026-12-05 13:19:05.111 UTC [452] ZUSAMMENHANG:  beim Aktualisieren von Tupel (0,12) in Relation »w22_dl«` + "\n" +
		`2026-12-05 13:19:05.111 UTC [452] ANWEISUNG:  UPDATE w22_dl SET v = v + 1 WHERE id = 2 AND 'deadlock secret' <> '';` + "\n" +
		`2026-12-05 13:19:05.438 UTC [459] FEHLER:  storniere Anfrage wegen Zeitüberschreitung der Anfrage` + "\n" +
		`2026-12-05 13:19:05.438 UTC [459] ANWEISUNG:  SET statement_timeout = '200ms'; SELECT pg_sleep(1), 'timeout secret'` + "\n" +
		`2026-12-05 13:19:05.542 UTC [466] FEHLER:  Relation »w22 sentinel« existiert nicht bei Zeichen 15` + "\n" +
		`2026-12-05 13:19:05.542 UTC [466] ANWEISUNG:  SELECT 1 FROM "w22 sentinel"` + "\n"

	measuredGermanCSV = `2026-12-05 13:18:10.177 UTC,"postgres","postgres",289,"127.0.0.1:33492",6b140f12.121,1,"DO",2026-12-05 13:18:10 UTC,38/2,762,FEHLER,23505,"doppelter Schlüsselwert verletzt Unique-Constraint »w22_p_pkey«","Schlüssel »(id)=(77)« existiert bereits.",,,,"SQL-Anweisung »INSERT INTO w22_p VALUES (77, 'frame secret')«` + "\n" +
		`PL/pgSQL-Funktion inline_code_block Zeile 1 bei SQL-Anweisung","DO $$ BEGIN INSERT INTO w22_p VALUES (77, 'frame secret'); INSERT INTO w22_p VALUES (77, 'frame secret'); END $$",,,"psql","client backend",,0` + "\n" +
		`2026-12-05 13:18:10.278 UTC,"postgres","postgres",297,"192.168.65.1:28077",6b140f12.129,1,"authentication",2026-12-05 13:18:10 UTC,40/1,0,FATAL,28P01,"Passwort-Authentifizierung für Benutzer »postgres« fehlgeschlagen","Verbindung stimmte mit Datei »/var/lib/postgresql/data/pg_hba.conf« Zeile 128 überein: »host all all all scram-sha-256«",,,,,,,,"","client backend",,0` + "\n" +
		`2026-12-05 13:18:12.359 UTC,"postgres","postgres",311,"127.0.0.1:33506",6b140f12.137,1,"UPDATE",2026-12-05 13:18:10 UTC,42/2,764,FEHLER,40P01,"Verklemmung (Deadlock) entdeckt","Prozess 311 wartet auf ShareLock-Sperre auf Transaktion 763; blockiert von Prozess 310.` + "\n" +
		`Prozess 310 wartet auf ShareLock-Sperre auf Transaktion 764; blockiert von Prozess 311.` + "\n" +
		`Prozess 311: UPDATE w22_dl SET v = v + 1 WHERE id = 1 AND 'deadlock secret' <> '';` + "\n" +
		`Prozess 310: UPDATE w22_dl SET v = v + 1 WHERE id = 2 AND 'deadlock secret' <> '';","Einzelheiten zur Anfrage finden Sie im Serverlog.",,,"beim Aktualisieren von Tupel (0,7) in Relation »w22_dl«","UPDATE w22_dl SET v = v + 1 WHERE id = 1 AND 'deadlock secret' <> '';",,,"psql","client backend",,0` + "\n"

	measuredGermanJSON = `{"timestamp":"2026-12-05 13:17:17.498 UTC","user":"postgres","dbname":"postgres","pid":147,"remote_host":"127.0.0.1","remote_port":57522,"session_id":"6b140edd.93","line_num":1,"ps":"DO","session_start":"2026-12-05 13:17:17 UTC","vxid":"11/2","txid":743,"error_severity":"ERROR","state_code":"23505","message":"doppelter Schlüsselwert verletzt Unique-Constraint »w22_p_pkey«","detail":"Schlüssel »(id)=(77)« existiert bereits.","context":"SQL-Anweisung »INSERT INTO w22_p VALUES (77, 'frame secret')«\nPL/pgSQL-Funktion inline_code_block Zeile 1 bei SQL-Anweisung","statement":"DO $$ BEGIN INSERT INTO w22_p VALUES (77, 'frame secret'); INSERT INTO w22_p VALUES (77, 'frame secret'); END $$","application_name":"psql","backend_type":"client backend","query_id":0}` + "\n" +
		`{"timestamp":"2026-12-05 13:17:17.774 UTC","user":"postgres","dbname":"postgres","pid":155,"remote_host":"192.168.65.1","remote_port":42365,"session_id":"6b140edd.9b","line_num":1,"ps":"authentication","session_start":"2026-12-05 13:17:17 UTC","vxid":"13/1","txid":0,"error_severity":"FATAL","state_code":"28P01","message":"Passwort-Authentifizierung für Benutzer »postgres« fehlgeschlagen","detail":"Verbindung stimmte mit Datei »/var/lib/postgresql/data/pg_hba.conf« Zeile 128 überein: »host all all all scram-sha-256«","backend_type":"client backend","query_id":0}` + "\n" +
		`{"timestamp":"2026-12-05 13:17:19.874 UTC","user":"postgres","dbname":"postgres","pid":168,"remote_host":"127.0.0.1","remote_port":57556,"session_id":"6b140edd.a8","line_num":1,"ps":"UPDATE","session_start":"2026-12-05 13:17:17 UTC","vxid":"14/2","txid":744,"error_severity":"ERROR","state_code":"40P01","message":"Verklemmung (Deadlock) entdeckt","detail":"Prozess 168 wartet auf ShareLock-Sperre auf Transaktion 745; blockiert von Prozess 169.\nProzess 169 wartet auf ShareLock-Sperre auf Transaktion 744; blockiert von Prozess 168.\nProzess 168: UPDATE w22_dl SET v = v + 1 WHERE id = 1 AND 'deadlock secret' <> '';\nProzess 169: UPDATE w22_dl SET v = v + 1 WHERE id = 2 AND 'deadlock secret' <> '';","hint":"Einzelheiten zur Anfrage finden Sie im Serverlog.","context":"beim Aktualisieren von Tupel (0,1) in Relation »w22_dl«","statement":"UPDATE w22_dl SET v = v + 1 WHERE id = 1 AND 'deadlock secret' <> '';","application_name":"psql","backend_type":"client backend","query_id":0}` + "\n"
)

// ended follows a stderr entry with one that proves where it ends: until then the tail holds
// the entry back, since another continuation line could still arrive.
func ended(format logFormat, log string) string {
	if format == logFormatStderr {
		return log + unrelatedTraffic
	}

	return log
}

func TestErrorMatchIsTheThreeLevelsLessTheOtherTwoTails(t *testing.T) {
	assert.Equal(t, []string{"ERROR", "FATAL", "PANIC"}, errorMatch.severity)
	require.Len(t, errorMatch.exclude, 2)
	assert.Equal(t, deadlockMatch, errorMatch.exclude[0])
	assert.Equal(t, timeoutMatch, errorMatch.exclude[1])
}

func TestErrorMatchTakesEveryErrorAndFatalEntryVerbatim(t *testing.T) {
	for _, stream := range errorStreams() {
		t.Run(string(stream.format), func(t *testing.T) {
			body, matched := matchBody(stream.format, errorMatch, stream.log)

			assert.Equal(t, 4, matched,
				"the unique violation, the missing database, the client's cancel and the NOWAIT "+
					"refusal: a cancel and a NOWAIT share their codes with the timeouts, "+
					"which is why the timeouts tail pairs those codes with a message")
			assert.Equal(t, stream.taken, body,
				"in the file's own format and order, the statement timeout left to its own tail "+
					"and the WARNING and LOG lines to nobody")
		})
	}
}

func TestErrorMatchCopiesTheWholeEvent(t *testing.T) {
	body, matched := matchBody(logFormatStderr, errorMatch, measuredUniqueViolation+measuredReload)

	require.Equal(t, 1, matched)
	assert.Equal(t, measuredUniqueViolation, body)
	assert.Contains(t, body, "DETAIL:  Key (id)=(4021) already exists.")
	assert.Contains(t, body, "STATEMENT:  INSERT INTO yc_errs_orders",
		"the lines that follow the ERROR belong to it, as they do in pg_deadlocks.txt")
}

func TestErrorMatchLeavesDeadlocksAndTimeoutsToTheirOwnTails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format logFormat
		log    string
	}{
		{name: "stderr deadlock", format: logFormatStderr, log: measuredDeadlock},
		{name: "stderr statement timeout", format: logFormatStderr, log: measuredStatementTimeout},
		{name: "stderr lock timeout", format: logFormatStderr, log: measuredLockTimeout},
		{name: "stderr idle-in-transaction timeout", format: logFormatStderr, log: measuredIdleTimeout},
		{name: "csvlog deadlock", format: logFormatCSV, log: measuredDeadlockCSV},
		{
			name: "csvlog statement timeout", format: logFormatCSV,
			log: timeoutCSV("ERROR", "57014", "canceling statement due to statement timeout"),
		},
		{
			name: "csvlog lock timeout", format: logFormatCSV,
			log: timeoutCSV("ERROR", "55P03", "canceling statement due to lock timeout"),
		},
		{
			name: "csvlog idle-in-transaction timeout", format: logFormatCSV,
			log: timeoutCSV("FATAL", "25P03", "terminating connection due to idle-in-transaction timeout"),
		},
		{name: "jsonlog deadlock", format: logFormatJSON, log: measuredDeadlockJSON},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := ended(tc.format, tc.log)

			_, own := matchBody(tc.format, deadlockMatch, log)
			_, timeouts := matchBody(tc.format, timeoutMatch, log)
			require.Equal(t, 1, own+timeouts, "the entry is its own tail's")

			_, matched := matchBody(tc.format, errorMatch, log)
			assert.Zero(t, matched, "so it is not written a second time")
		})
	}
}

// Every entry at ERROR, FATAL or PANIC is copied by exactly one of the three tails, and
// nothing below ERROR by the errors tail: none is lost between them, none written twice.
func TestEveryErrorEntryIsCopiedByExactlyOneTail(t *testing.T) {
	type entry struct {
		format  logFormat
		log     string
		isError bool
	}

	entries := []entry{
		{logFormatStderr, measuredUniqueViolation, true},
		{logFormatStderr, measuredWarning, false},
		{logFormatStderr, measuredTimeoutBeside, true},
		{logFormatStderr, measuredMissingDatabase, true},
		{logFormatStderr, measuredUserCancel, true},
		{logFormatStderr, measuredNowait, true},
		{logFormatStderr, measuredReload, false},
		{logFormatStderr, measuredDeadlock, true},
		{logFormatStderr, measuredLockTimeout, true},
		{logFormatStderr, measuredIdleTimeout, true},
		{logFormatStderr, unrelatedTraffic, false},
		{logFormatCSV, measuredUniqueViolationCSV, true},
		{logFormatCSV, measuredWarningCSV, false},
		{logFormatCSV, measuredTimeoutBesideCSV, true},
		{logFormatCSV, measuredMissingDatabaseCSV, true},
		{logFormatCSV, measuredUserCancelCSV, true},
		{logFormatCSV, measuredNowaitCSV, true},
		{logFormatCSV, measuredReloadCSV, false},
		{logFormatCSV, measuredDeadlockCSV, true},
		{logFormatCSV, unrelatedCSV, false},
		{logFormatJSON, measuredUniqueViolationJSON, true},
		{logFormatJSON, measuredWarningJSON, false},
		{logFormatJSON, measuredTimeoutBesideJSON, true},
		{logFormatJSON, measuredMissingDatabaseJSON, true},
		{logFormatJSON, measuredUserCancelJSON, true},
		{logFormatJSON, measuredNowaitJSON, true},
		{logFormatJSON, measuredReloadJSON, false},
		{logFormatJSON, measuredDeadlockJSON, true},
		{logFormatJSON, unrelatedJSON, false},
	}

	for i, e := range entries {
		first, _, _ := strings.Cut(e.log, "\n")

		var copiedBy []string

		for name, m := range map[string]eventMatch{
			"pg_deadlocks": deadlockMatch, "pg_timeouts": timeoutMatch, "errors": errorMatch,
		} {
			if _, matched := matchBody(e.format, m, ended(e.format, e.log)); matched > 0 {
				copiedBy = append(copiedBy, name)
			}
		}

		if e.isError {
			assert.Len(t, copiedBy, 1, "entry %d (%s) %s", i, e.format, first)
		} else {
			assert.Empty(t, copiedBy, "entry %d (%s) %s", i, e.format, first)
		}
	}
}

// Measured on 17.12: entries the error tail does not copy, each with a later line that
// holds a level's keyword inside a value.
const (
	keywordInTimeoutStatement = "2026-11-28 04:12:33.861 UTC [98] ERROR:  canceling statement due to statement timeout\n" +
		"2026-11-28 04:12:33.861 UTC [98] STATEMENT:  SELECT pg_sleep(2) WHERE 'ERROR: card declined' <> '' AND 530901 > 0;\n"

	keywordInDeadlockReport = "2026-11-28 04:12:35.916 UTC [99] ERROR:  deadlock detected\n" +
		"2026-11-28 04:12:35.916 UTC [99] DETAIL:  Process 99 waits for ShareLock on transaction 772; blocked by process 100.\n" +
		"\tProcess 100 waits for ShareLock on transaction 771; blocked by process 99.\n" +
		"\tProcess 99: UPDATE g_dl SET v = 'ERROR: card declined' WHERE id = 2;\n" +
		"\tProcess 100: UPDATE g_dl SET v = 'FATAL: card declined' WHERE id = 1;\n" +
		"2026-11-28 04:12:35.916 UTC [99] HINT:  See server log for query details.\n" +
		"2026-11-28 04:12:35.916 UTC [99] CONTEXT:  while updating tuple (0,2) in relation \"g_dl\"\n" +
		"2026-11-28 04:12:35.916 UTC [99] STATEMENT:  UPDATE g_dl SET v = 'ERROR: card declined' WHERE id = 2;\n"

	keywordInLoggedStatement = "2026-11-28 04:12:35.974 UTC [101] LOG:  duration: 0.895 ms  statement: UPDATE g_jobs SET note = 'x',\n" +
		"\t  last_error = 'PG::UniqueViolation: ERROR:  duplicate key bob@example.com' WHERE id = 530902;\n"

	keywordInBindValue = "2026-11-28 04:12:35.976 UTC [101] LOG:  duration: 0.020 ms  execute <unnamed>: SELECT count(*) FROM g_jobs WHERE last_error = $1 AND id > $2\n" +
		"2026-11-28 04:12:35.976 UTC [101] DETAIL:  Parameters: $1 = 'ERROR: card declined', $2 = '530904'\n"

	keywordInLoggedPlan = "2026-11-28 04:12:36.004 UTC [102] LOG:  duration: 0.019 ms  plan:\n" +
		"\tQuery Text: SELECT count(*) FROM g_jobs WHERE last_error = 'ERROR: card declined' AND id > 530903;\n" +
		"\tAggregate  (cost=4.30..4.31 rows=1 width=8)\n" +
		"\t  ->  Index Scan using g_jobs_pkey on g_jobs  (cost=0.28..4.30 rows=1 width=0)\n" +
		"\t        Index Cond: (id > 530903)\n" +
		"\t        Filter: (last_error = 'ERROR: card declined'::text)\n"
)

// A line that continues an entry is a statement's, a plan's or a bind value's text, so a
// level's keyword in it opens no entry.
func TestErrorMatchTakesNoLineOfAnotherEntry(t *testing.T) {
	for name, log := range map[string]string{
		"a timeout's statement":  keywordInTimeoutStatement,
		"a deadlock's report":    keywordInDeadlockReport,
		"a logged statement":     keywordInLoggedStatement,
		"a logged bind value":    keywordInBindValue,
		"a logged plan":          keywordInLoggedPlan,
		"a line with no opening": "\t  note = 'ERROR: card declined'\n",
	} {
		body, matched := matchBody(logFormatStderr, errorMatch, log+measuredReload)

		assert.Zero(t, matched, name)
		assert.Empty(t, body, name)
	}

	body, matched := matchBody(logFormatStderr, checkpointMatch,
		"2026-11-28 04:12:36.004 UTC [102] ERROR:  relation \"pglog\" does not exist at character 13\n"+
			"2026-11-28 04:12:36.004 UTC [102] STATEMENT:  INSERT INTO pglog VALUES ('LOG:  checkpoint complete: wrote 5 buffers')\n"+
			measuredReload)
	assert.Zero(t, matched, "the checkpoint tail, which copies what it takes as written")
	assert.Empty(t, body)
}

// An entry cut at the line cap is still that entry: the lines after the cut open nothing.
func TestErrorMatchTakesNothingFromTheRestOfACutEntry(t *testing.T) {
	var log strings.Builder

	log.WriteString("2026-11-28 04:12:36.336 UTC [103] ERROR:  division by zero\n" +
		"2026-11-28 04:12:36.336 UTC [103] STATEMENT:  SELECT 1/0,\n")

	for i := range MaxEventLines + 60 {
		if i == MaxEventLines+30 {
			log.WriteString("\t  'ERROR: card declined',\n")

			continue
		}

		log.WriteString("\t  'filler',\n")
	}

	log.WriteString("\t  1;\n")

	read := &tailRead{redaction: &logRedaction{}}
	events, _, _, matched := matchEvents([]byte(log.String()+measuredReload), logFormatStderr, errorMatch, read)

	require.Equal(t, 1, matched, "the entry, up to the cap")
	assert.Equal(t, MaxEventLines, strings.Count(string(events[0]), "\n"))
	assert.NotContains(t, string(events[0]), "card declined")
}

// Measured on 17.12 with application_name 'worker DETAIL:' and %a in log_line_prefix: the
// expanded prefix holds a field's keyword before the level's. The second prefix has %l too,
// which numbers each line of an entry apart.
const (
	plainPrefixError = "2026-11-28 14:09:26.917 UTC [73] psql ERROR:  division by zero\n" +
		"2026-11-28 14:09:26.917 UTC [73] psql STATEMENT:  SELECT 1/0;\n"

	keywordPrefixErrors = "2026-11-28 14:09:26.946 UTC [74] worker DETAIL: ERROR:  duplicate key value violates unique constraint \"g_px_only_one\"\n" +
		"2026-11-28 14:09:26.946 UTC [74] worker DETAIL: DETAIL:  Key (id)=(530971) already exists.\n" +
		"2026-11-28 14:09:26.946 UTC [74] worker DETAIL: STATEMENT:  INSERT INTO g_px VALUES (530971, 'alice@example.com');\n" +
		"2026-11-28 14:09:26.948 UTC [74] worker DETAIL: ERROR:  invalid input syntax for type integer: \"ERROR: alice\" at character 8\n" +
		"2026-11-28 14:09:26.948 UTC [74] worker DETAIL: STATEMENT:  SELECT 'ERROR: alice'::int;\n"

	numberedPrefixError = "2026-11-28 14:11:01.216 UTC [95-1] psql ERROR:  division by zero\n" +
		"2026-11-28 14:11:01.216 UTC [95-2] psql STATEMENT:  SELECT 1/0;\n"

	numberedKeywordPrefixErrors = "2026-11-28 14:11:01.243 UTC [96-1] worker DETAIL: ERROR:  duplicate key value violates unique constraint \"g_px_only_one\"\n" +
		"2026-11-28 14:11:01.243 UTC [96-2] worker DETAIL: DETAIL:  Key (id)=(530971) already exists.\n" +
		"2026-11-28 14:11:01.243 UTC [96-3] worker DETAIL: STATEMENT:  INSERT INTO g_px VALUES (530971, 'alice@example.com');\n" +
		"2026-11-28 14:11:01.244 UTC [96-4] worker DETAIL: ERROR:  invalid input syntax for type integer: \"ERROR: alice\" at character 8\n" +
		"2026-11-28 14:11:01.244 UTC [96-5] worker DETAIL: STATEMENT:  SELECT 'ERROR: alice'::int;\n"

	plainPrefixLog    = "2026-11-28 14:09:20.000 UTC [62]  LOG:  checkpoint starting: time\n"
	numberedPrefixLog = "2026-11-28 14:11:00.000 UTC [62-7]  LOG:  checkpoint starting: time\n"
)

// An entry is its first line and the lines that carry its prefix and then a field's
// keyword. A field's keyword inside another session's prefix makes its entries neither
// part of the entry before nor less than entries.
func TestErrorMatchTakesAnEntryWhosePrefixHoldsAFieldKeyword(t *testing.T) {
	for name, tc := range map[string]struct {
		log     string
		entries int
	}{
		"after a line that is no error":       {plainPrefixLog + keywordPrefixErrors, 2},
		"after another session's error":       {plainPrefixError + keywordPrefixErrors, 3},
		"numbered, after a line no error":     {numberedPrefixLog + numberedKeywordPrefixErrors, 2},
		"numbered, after another's error":     {numberedPrefixError + numberedKeywordPrefixErrors, 3},
		"where the file opens with the entry": {keywordPrefixErrors, 2},
	} {
		read := &tailRead{redaction: &logRedaction{}}
		read.entry.known = name == "where the file opens with the entry"

		events, _, _, matched := matchEvents([]byte(tc.log+plainPrefixLog), logFormatStderr, errorMatch, read)
		body := string(bytes.Join(events, nil))

		assert.Equal(t, tc.entries, matched, name)
		assert.Equal(t, 1, strings.Count(body, `"g_px_only_one"`), name)
		assert.Contains(t, body, "DETAIL:  Key (id)=(<redacted>) already exists.", name)
		assert.Contains(t, body, "STATEMENT:  INSERT INTO g_px VALUES (<redacted>, '<redacted>');", name)
		assert.Contains(t, body, `invalid input syntax for type integer: "<redacted>" at character 8`, name)
		assert.Contains(t, body, "STATEMENT:  SELECT '<redacted>'::int;", name)
		assert.NotContains(t, body, "alice", name)
		assert.NotContains(t, body, "530971", name)
	}
}

// Before the tail has read any entry's first line it cannot tell such an entry from the
// field of one that opened earlier, so it takes neither.
func TestErrorMatchTakesNoAmbiguousLineBeforeItKnowsAnEntry(t *testing.T) {
	read := &tailRead{redaction: &logRedaction{}}

	events, _, _, matched := matchEvents([]byte(keywordPrefixErrors+plainPrefixLog), logFormatStderr, errorMatch, read)
	assert.Zero(t, matched)
	assert.Empty(t, events)

	events, _, _, matched = matchEvents([]byte(keywordPrefixErrors+plainPrefixLog), logFormatStderr, errorMatch, read)
	assert.Equal(t, 2, matched, "the same lines once an entry is known")
	assert.NotContains(t, string(bytes.Join(events, nil)), "alice")
}

func TestPrefixLengthComparesDigitRunsAsEqual(t *testing.T) {
	for _, tc := range []struct {
		line, prefix string
		want         int
	}{
		{"2026-11-28 14:11:01.243 UTC [96-3] worker STATEMENT:  x", "2026-11-28 14:11:01.243 UTC [96-1] worker ", 42},
		{"2026-11-28 14:11:02.001 UTC [1043-12] worker STATEMENT:  x", "2026-11-28 14:11:01.243 UTC [96-1] worker ", 45},
		{"2026-11-28 14:11:01.243 UTC [96-3] psql STATEMENT:  x", "2026-11-28 14:11:01.243 UTC [96-1] worker ", -1},
		{"\tcontinued", "2026-11-28 14:11:01.243 UTC [96-1] ", -1},
		{"STATEMENT:  x", "", 0},
		{"short", "longer prefix ", -1},
	} {
		assert.Equal(t, tc.want, prefixLength(tc.line, tc.prefix), tc.line)
	}
}

// A message past the tail's line cap loses its closing quote with the cut. What is left of
// the value is still a value, and the entry after it is its own.
func TestErrorTailRedactsAMessageTheLineCapCut(t *testing.T) {
	var log strings.Builder

	log.WriteString("2026-11-28 15:03:57.694 UTC [76] ERROR:  invalid input syntax for type integer: \"alice@example.com\n")

	for i := range MaxEventLines + 50 {
		fmt.Fprintf(&log, "\tline %d bob@example.com\n", i)
	}

	log.WriteString("\t\" at character 8\n" +
		"2026-11-28 15:03:57.694 UTC [76] STATEMENT:  SELECT 'alice@example.com\n\tbob@example.com'::int;\n" +
		"2026-11-28 15:03:57.695 UTC [76] ERROR:  division by zero\n" +
		"2026-11-28 15:03:57.695 UTC [76] STATEMENT:  SELECT 1/0 WHERE 'carol@example.com' <> '';\n" +
		measuredReload)

	read := &tailRead{redaction: &logRedaction{}}
	events, _, _, matched := matchEvents([]byte(log.String()), logFormatStderr, errorMatch, read)

	require.Equal(t, 2, matched)
	assert.Equal(t, "2026-11-28 15:03:57.694 UTC [76] ERROR:  invalid input syntax for type integer: \"<redacted>\n", string(events[0]),
		"the error is kept, and the part of its value the cap left is replaced")
	assert.Equal(t, "2026-11-28 15:03:57.695 UTC [76] ERROR:  division by zero\n"+
		"2026-11-28 15:03:57.695 UTC [76] STATEMENT:  SELECT <redacted>/<redacted> WHERE '<redacted>' <> '<redacted>';\n", string(events[1]))
}

// A field the cap cut is replaced from where its value opens, whichever shape it had.
func TestRedactCutFields(t *testing.T) {
	for _, tc := range []struct {
		kind     logField
		in, want string
	}{
		{fieldMessage, "invalid input syntax for type json: \"{\"a\": \"alice\n\"b", "invalid input syntax for type json: \"<redacted>"},
		{fieldMessage, "malformed array literal: \"{alice,\nbob", "malformed array literal: \"<redacted>"},
		{fieldDetail, "Key (email, note)=(alice@example.com, line 1\nline 2", "Key (email, note)=(<redacted>"},
		{fieldDetail, "Key (note)=(a (b) c\nline 2 alice", "Key (note)=(<redacted>"},
		{fieldDetail, "Failing row contains (7, alice@example.com, line 1\nline 2", "Failing row contains (<redacted>"},
		{fieldDetail, "parameters: p = 'alice\nbob", "parameters: p = '<redacted>"},
		{fieldMessage, "division by zero", "division by zero"},
	} {
		got, _ := (&logRedaction{}).cutField("", tc.kind, tc.in)

		assert.Equal(t, tc.want, got)
	}
}

// An entry whose end the tail did not see is read as cut only where its last field leaves
// a value open. One that is whole reads as any other entry does.
func TestRedactAnEntryWhoseEndIsUnproven(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"a quoted value still open",
			"2026-11-28 15:03:57.694 UTC [76] ERROR:  invalid input syntax for type integer: \"alice@example.com\n\tbob@example.com\n",
			"2026-11-28 15:03:57.694 UTC [76] ERROR:  invalid input syntax for type integer: \"<redacted>\n"},
		{"a key's value still open",
			"2026-11-28 15:03:57.694 UTC [76] ERROR:  duplicate key value violates unique constraint \"notes_pkey\"\n" +
				"2026-11-28 15:03:57.694 UTC [76] DETAIL:  Key (body)=(alice@example.com\n\tbob@example.com\n",
			"2026-11-28 15:03:57.694 UTC [76] ERROR:  duplicate key value violates unique constraint \"notes_pkey\"\n" +
				"2026-11-28 15:03:57.694 UTC [76] DETAIL:  Key (body)=(<redacted>\n"},
		{"a whole message in no listed shape keeps the name it quotes",
			"2026-11-28 15:03:57.694 UTC [76] ERROR:  relation \"orders\" does not exist at character 15\n",
			"2026-11-28 15:03:57.694 UTC [76] ERROR:  relation \"orders\" does not exist at character 15\n"},
		{"a whole message in a listed shape loses its value as usual",
			"2026-11-28 15:03:57.694 UTC [76] ERROR:  invalid input syntax for type integer: \"alice@example.com\"\n",
			"2026-11-28 15:03:57.694 UTC [76] ERROR:  invalid input syntax for type integer: \"<redacted>\"\n"},
	} {
		got, _ := (&logRedaction{}).endedEvent([]byte(tc.in), logFormatStderr, endUnproven)

		assert.Equal(t, tc.want, string(got), tc.name)
	}
}

// Constructed, not measured: a PANIC takes the server down, and the matrix servers are shared.
func TestErrorMatchTakesAPanic(t *testing.T) {
	panicLine := "2026-09-27 01:51:00.000 UTC [31] PANIC:  could not write to file \"pg_wal/xlogtemp.31\": No space left on device\n"

	body, matched := matchBody(logFormatStderr, errorMatch, panicLine+measuredReload)
	require.Equal(t, 1, matched)
	assert.Equal(t, panicLine, body)

	record := strings.Replace(measuredMissingDatabaseCSV, ",FATAL,3D000,", ",PANIC,53100,", 1)
	_, matched = matchBody(logFormatCSV, errorMatch, record)
	assert.Equal(t, 1, matched)

	line := strings.Replace(measuredMissingDatabaseJSON, `"error_severity":"FATAL"`, `"error_severity":"PANIC"`, 1)
	_, matched = matchBody(logFormatJSON, errorMatch, line)
	assert.Equal(t, 1, matched)
}

// Constructed: the German catalogue's word for ERROR. A translated level is not taken, as no
// tail takes a translated keyword; matched=0 there under-reports rather than mis-bounds.
func TestErrorMatchReadsTheEnglishLevelsOnly(t *testing.T) {
	translated := strings.Replace(measuredUniqueViolation, "] ERROR:  ", "] FEHLER:  ", 1)

	_, matched := matchBody(logFormatStderr, errorMatch, translated)
	assert.Zero(t, matched)

	_, matched = matchBody(logFormatCSV, errorMatch,
		strings.Replace(measuredUniqueViolationCSV, ",ERROR,23505,", ",FEHLER,23505,", 1))
	assert.Zero(t, matched)
}

func TestStderrSeverityNamesTheLevel(t *testing.T) {
	for _, tc := range []struct {
		line, severity string
	}{
		{measuredMissingDatabase, "FATAL"},
		{measuredUserCancel, "ERROR"},
		{measuredWarning, "WARNING"},
		{measuredReload, "LOG"},
		{"2026-09-27 01:50:00.075 UTC [12463] STATEMENT:  SELECT pg_sleep(5)", ""},
	} {
		first, _, _ := strings.Cut(tc.line, "\n")

		at, severity, _ := stderrSeverity(first)

		assert.Equal(t, tc.severity, severity, first)
		assert.Equal(t, tc.severity == "", at < 0, first)
	}
}

func TestErrorsArtifact(t *testing.T) {
	artifact := NewErrors().Artifact()

	assert.Equal(t, "pg_errors", artifact.Name)
	assert.Equal(t, "pg_errors.txt", artifact.FileName)
	assert.Equal(t, "cluster", artifact.Scope)
	assert.Equal(t, formatText, artifact.Format, "the body is the server's log bytes")
	assert.Equal(t, Every(DefaultLogTailInterval), artifact.Schedule, "the other tails' 10s poll")
	assert.True(t, artifact.NoHeaders, "the file holds the log's entries alone")

	var _ Collector = NewErrors()
	var _ Closing = NewErrors()
}

// The measured stream across a 30s window: the WARNING ends the unique violation in
// the first write, and the NOWAIT refusal ends the client's cancel held since the second.
var errorsGoldenWrites = []string{
	measuredUniqueViolation + measuredWarning,
	measuredTimeoutBeside + measuredMissingDatabase + measuredUserCancel,
	measuredNowait + measuredReload,
}

func TestErrorsGoldenFull(t *testing.T) {
	collector := NewErrors()
	results := runLogGoldenWindow(t, collector, logFormatStderr,
		priorTraffic, errorsGoldenWrites, 30*time.Second, logGoldenClock(t, 3))

	require.Equal(t, StatusComplete, results[0].Status)

	artifact := artifactText(t, results[0])

	for line := range strings.SplitSeq(artifact, "\n") {
		assert.False(t, strings.HasPrefix(line, "#"), "no header line, only the log's entries: %s", line)
	}

	assert.NotContains(t, artifact, "statement timeout", "pg_timeouts.txt's")
	assert.NotContains(t, artifact, "WARNING:", "below the three levels")

	assert.Equal(t, bloatGolden(t, "pg_errors_full.txt"), artifact)

	assert.Equal(t, TailSummary{Read: true, Entries: 4}, collector.Summary(),
		"the four entries the file holds, read in every sample and the drain")
}

func TestErrorsUnreadableLogLeavesTheFileEmpty(t *testing.T) {
	collector := NewErrors()
	results := runRemoteGoldenWindow(t, collector, 30*time.Second, logGoldenClock(t, 3))

	require.Equal(t, StatusComplete, results[0].Status)

	assert.Empty(t, artifactText(t, results[0]), "no entry was read, and no line in the file says why")

	const path = "/var/lib/postgresql/18/docker/log/postgresql-2026-08-15_000000.log"

	assert.Equal(t, TailSummary{
		UnreadSamples: 3,
		NotRead:       reasonUnreadable,
		NotReadPath:   path,
		unread: dbcore.LogState{
			Path: path,
			Why:  path + " does not exist on this machine",
			Fix:  "Run the agent on the database's machine to read the log.",
		},
	}, collector.Summary(), "the summary does")
}

func TestErrorsRedactionReplacesEveryValueTheMeasuredErrorsQuote(t *testing.T) {
	written := strings.NewReplacer(
		"Key (id)=(1) already exists.", "Key (id)=(<redacted>) already exists.",
		"INSERT INTO p VALUES (1);", "INSERT INTO p VALUES (<redacted>);",
		"Key (pid)=(99) is not present", "Key (pid)=(<redacted>) is not present",
		"VALUES (1, 99, 'fk secret', 5);", "VALUES (<redacted>, <redacted>, '<redacted>', <redacted>);",
		"Failing row contains (2, 1, check secret, -5).", "Failing row contains (<redacted>).",
		"VALUES (2, 1, 'check secret', -5);", "VALUES (<redacted>, <redacted>, '<redacted>', -<redacted>);",
		"Failing row contains (3, 1, null, 5).", "Failing row contains (<redacted>).",
		"VALUES (3, 1, NULL, 5);", "VALUES (<redacted>, <redacted>, NULL, <redacted>);",
		`integer: "abc secret" at character 8`, `integer: "<redacted>" at character 8`,
		"SELECT 'abc secret'::int;", "SELECT '<redacted>'::int;",
		`Token "secret" is invalid.`, `Token "<redacted>" is invalid.`,
		`JSON data, line 1: {"card": 4111 secret...`, `JSON data, line 1: <redacted>`,
		`SELECT '{"card": 4111 secret}'::json;`, "SELECT '<redacted>'::json;",
		`integer: "multi line secret" at character 13`, `integer: "<redacted>" at character 13`,
		"SELECT 1,\n\t  'multi line secret'::int;", "SELECT <redacted>,\n\t  '<redacted>'::int;",
		"DO $$ BEGIN RAISE EXCEPTION 'customer % over limit', 12345 USING DETAIL = 'balance 99.50', HINT = 'call 555-0100'; END $$;",
		"DO $$<redacted>$$;",
		"QUERY:  SELEC 'exec secret'", "QUERY:  SELEC '<redacted>'",
		"DO $$ BEGIN EXECUTE 'SELEC ''exec secret'''; END $$;", "DO $$<redacted>$$;",
		`SQL statement "INSERT INTO p VALUES (1)"`, `SQL statement "INSERT INTO p VALUES (<redacted>)"`,
		"DO $$ BEGIN INSERT INTO p VALUES (1); END $$;", "DO $$<redacted>$$;",
		`integer: "x secret"`, `integer: "<redacted>"`,
		`column id: "x secret"`, `column id: "<redacted>"`,
		"Failing row contains (11, 1, bad, -7).", "Failing row contains (<redacted>).",
		"COPY c, line 2: \"11\t1\tbad\t-7\"", `COPY c, line 2: "<redacted>"`,
		`integer: "bind secret"`, `integer: "<redacted>"`,
		"$1 = 'bind secret'", "$1 = '<redacted>'",
		"$1 = '5', $2 = 'param secret'", "$1 = '<redacted>', $2 = '<redacted>'",
		"SELECT 1 / ($1::int - 5), $2::text", "SELECT <redacted> / ($1::int - <redacted>), $2::text",
	)

	for _, stream := range []struct {
		format logFormat
		log    string
	}{
		{logFormatStderr, measuredValueErrors},
		{logFormatCSV, measuredValueErrorsCSV},
		{logFormatJSON, measuredValueErrorsJSON},
	} {
		t.Run(string(stream.format), func(t *testing.T) {
			body, matched, redacted := matchWritten(stream.format, errorMatch, NewErrors().tail.redaction,
				ended(stream.format, stream.log))

			require.Equal(t, 15, matched)

			if stream.format == logFormatStderr {
				assert.Equal(t, written.Replace(measuredValueErrors), body,
					"the messages, codes, names, positions and frames stay; the values go")
			}

			assert.NotContains(t, body, "secret", "no value in a message, statement, internal query or bound parameter survives")
			assert.Equal(t, 42, redacted, "one for each replacement, the same in every format")

			for _, kept := range []string{
				"duplicate key value violates unique constraint", "p_pkey", "c_pid_fkey", "c_amount_check",
				"null value in column", "syntax error at or near", "SELEC", "INSERT INTO c VALUES (",
				"COPY c FROM stdin", "SELECT $1::int",
				"PL/pgSQL function inline_code_block line 1 at SQL statement",
				"Key (id)=(<redacted>) already exists.", "Key (pid)=(<redacted>) is not present in table",
				"Failing row contains (<redacted>).", "unnamed portal with parameters: $1 = '<redacted>', $2 = '<redacted>'",
			} {
				assert.Contains(t, body, kept)
			}

			assert.Contains(t, body, "customer 12345 over limit",
				"an application's own RAISE text is in no shape the agent knows, and stays")
		})
	}
}

func TestErrorsRedactionOfTheStreamsTheGoldenReads(t *testing.T) {
	for _, stream := range errorStreams() {
		t.Run(string(stream.format), func(t *testing.T) {
			body, matched, redacted := matchWritten(stream.format, errorMatch, NewErrors().tail.redaction,
				ended(stream.format, stream.log))

			require.Equal(t, 4, matched)
			assert.Equal(t, 5, redacted, "the key's value and the four values in three statements: the FATAL at connection has none")
			assert.NotContains(t, body, "4021")
			assert.NotContains(t, body, "pending")
			assert.Contains(t, body, "yc_no_such_database", "a database's name is a name")
		})
	}
}

func TestRedactMessage(t *testing.T) {
	for _, tt := range []struct {
		message string
		want    string
	}{
		// Values.
		{`invalid input syntax for type integer: "abc secret" at character 8`, `invalid input syntax for type integer: "<redacted>" at character 8`},
		{`22P02: invalid input syntax for type uuid: "abc"`, `22P02: invalid input syntax for type uuid: "<redacted>"`},
		{`invalid input value for enum mood: "sad"`, `invalid input value for enum mood: "<redacted>"`},
		{`value "99999999999" is out of range for type integer`, `value "<redacted>" is out of range for type integer`},
		{`"1e400" is out of range for type double precision`, `"<redacted>" is out of range for type double precision`},
		{`date/time field value out of range: "2026-13-45"`, `date/time field value out of range: "<redacted>"`},
		{`invalid value "xx" for "MM"`, `invalid value "<redacted>" for "MM"`},
		{`malformed array literal: "{1,2"`, `malformed array literal: "<redacted>"`},
		{`invalid byte sequence for encoding "UTF8": 0xff 0xfe`, `invalid byte sequence for encoding "UTF8": <redacted>`},
		{`unterminated quoted string at or near "'abc" at character 8`, `unterminated quoted string at or near "<redacted>" at character 8`},
		{`unterminated /* comment at or near "/* user=alice" at character 10`, `unterminated /* comment at or near "<redacted>" at character 10`},
		{`unterminated quoted identifier at or near ""ssn = '123-45-6789'" at character 8`, `unterminated quoted identifier at or near "<redacted>" at character 8`},
		{`syntax error at or near "'secret'" at character 15`, `syntax error at or near "<redacted>" at character 15`},
		{`syntax error at or near "42"`, `syntax error at or near "<redacted>"`},
		{`invalid value for parameter "work_mem": "lots"`, `invalid value for parameter "work_mem": "<redacted>"`},

		// Measured on 17.12 and 18.7: input the datetime, text search, network and JSON
		// readers quote.
		{`date out of range: "5874899-05-30" at character 8`, `date out of range: "<redacted>" at character 8`},
		{`timestamp out of range: "530998-01-01 00:00:00" at character 8`, `timestamp out of range: "<redacted>" at character 8`},
		{`time zone displacement out of range: "2026-01-01 00:00:00+5309" at character 8`, `time zone displacement out of range: "<redacted>" at character 8`},
		{`syntax error in tsquery: "alice & & bob"`, `syntax error in tsquery: "<redacted>"`},
		{`no operand in tsquery: "alice &"`, `no operand in tsquery: "<redacted>"`},
		{`syntax error in tsvector: "alice 'x" at character 8`, `syntax error in tsvector: "<redacted>" at character 8`},
		{`invalid cidr value: "10.53.9.7/8" at character 8`, `invalid cidr value: "<redacted>" at character 8`},
		{`invalid octet value in "macaddr" value: "08:00:2b:01:02:530" at character 8`, `invalid octet value in "macaddr" value: "<redacted>" at character 8`},
		{`path element at position 2 is not an integer: "alice"`, `path element at position 2 is not an integer: "<redacted>"`},
		{`argument "alice" of jsonpath item method .double() is invalid for type double precision`, `argument "<redacted>" of jsonpath item method .double() is invalid for type double precision`},
		{`datetime format is not recognized: "alice"`, `datetime format is not recognized: "<redacted>"`},
		{`duplicate JSON object key value: "alice"`, `duplicate JSON object key value: <redacted>`},

		// Any other message that ends on a quoted text after a colon, measured on 17.12:
		// input the list does not name, and a name, which goes the same way.
		{`invalid size: "12 parsecs"`, `invalid size: "<redacted>"`},
		{`invalid regular expression option: "q"`, `invalid regular expression option: "<redacted>"`},
		{`invalid snapshot identifier: "0000-alice"`, `invalid snapshot identifier: "<redacted>"`},
		{`invalid size: "a: "b" c"`, `invalid size: "<redacted>"`},
		{`unrecognized privilege type: "SELEKT"`, `unrecognized privilege type: "<redacted>"`},

		// Names, and messages that quote nothing: the shapes that must not match.
		{`syntax error at or near "SELEC" at character 1`, `syntax error at or near "SELEC" at character 1`},
		{`duplicate key value violates unique constraint "p_pkey"`, `duplicate key value violates unique constraint "p_pkey"`},
		{`relation "orders" does not exist`, `relation "orders" does not exist`},
		{`null value in column "note" of relation "c" violates not-null constraint`, `null value in column "note" of relation "c" violates not-null constraint`},
		{`invalid input syntax for type json`, `invalid input syntax for type json`},
		{`division by zero`, `division by zero`},
		{`could not open file "base/5/16412": No such file or directory`, `could not open file "base/5/16412": No such file or directory`},
		{`syntax error at or near ":" at character 9`, `syntax error at or near ":" at character 9`},
		{`conflict detected on relation "public.t": conflict=insert_exists`, `conflict detected on relation "public.t": conflict=insert_exists`},
		{`column "note" is of type integer but expression is of type text`, `column "note" is of type integer but expression is of type text`},
	} {
		t.Run(tt.message, func(t *testing.T) {
			got, redacted := redactMessage(tt.message, false)

			assert.Equal(t, tt.want, got)
			assert.Equal(t, strings.Count(tt.want, redactedValue), redacted)
		})
	}
}

func TestRedactDetail(t *testing.T) {
	for _, tt := range []struct {
		name     string
		sqlstate string
		detail   string
		want     string
	}{
		{name: "a unique key", detail: "Key (id)=(1) already exists.", want: "Key (id)=(<redacted>) already exists."},
		{name: "a missing referenced key", detail: `Key (pid)=(99) is not present in table "p".`, want: `Key (pid)=(<redacted>) is not present in table "p".`},
		{name: "a key still referenced", detail: `Key (id)=(5) is still referenced from table "c".`, want: `Key (id)=(<redacted>) is still referenced from table "c".`},
		{name: "an exclusion conflict", detail: "Key (a)=(1) conflicts with existing key (a)=(2).", want: "Key (a)=(<redacted>) conflicts with existing key (a)=(<redacted>)."},
		{name: "an expression index", detail: "Key (lower(email::text))=(a@example.com) already exists.", want: "Key (lower(email::text))=(<redacted>) already exists."},
		{name: "a value holding a parenthesis", detail: "Key (note)=(a) b) already exists.", want: "Key (note)=(<redacted>) already exists."},
		{name: "a failing row", detail: "Failing row contains (2, 1, check secret, -5).", want: "Failing row contains (<redacted>)."},
		{
			// measured on 19.0: the remote row before the key
			name: "a replication conflict's rows", sqlstate: "23505",
			detail: "Could not apply remote change: remote row (1, paid).\n" +
				"Key already exists in unique index \"c_pkey\", modified locally in transaction 674 at 2026-12-06 11:50:27.264985+00: " +
				"key (id)=(1), local row (1, due).",
			want: "Could not apply remote change: remote row (<redacted>).",
		},
		{
			// measured on 18.7: the key on the line after the message
			name: "a replication conflict's key and rows", sqlstate: "23505",
			detail: "Key already exists in unique index \"c_pkey\", modified locally in transaction 764 at 2026-12-06 11:50:04.456011+00.\n" +
				"Key (id)=(1); existing local row (1, due); remote row (1, paid).",
			want: "Key already exists in unique index \"c_pkey\", modified locally in transaction 764 at 2026-12-06 11:50:04.456011+00.\n" +
				"Key (id)=(<redacted>).",
		},
		{name: "a partition key", detail: "Partition key of the failing row contains (region) = (eu).", want: "Partition key of the failing row contains (region) = (<redacted>)."},
		{name: "a json token", detail: `Token "secret" is invalid.`, want: `Token "<redacted>" is invalid.`},
		{name: "a json expectation", detail: `Expected ":", but found "x".`, want: `Expected ":", but found "<redacted>".`},
		{
			name:   "a translated key, by its shape",
			detail: "Schlüssel »(id)=(4021)« existiert bereits.",
			want:   "Schlüssel »(id)=(<redacted>)« existiert bereits.",
		},
		{
			name: "a translated failing row, by its code", sqlstate: "23514",
			detail: "Fehlgeschlagene Zeile enthält (2, 1, x, -5).",
			want:   "<redacted>",
		},
		{
			name:   "the same without a code: stderr, where only English is matched",
			detail: "Fehlgeschlagene Zeile enthält (2, 1, x, -5).",
			want:   "Fehlgeschlagene Zeile enthält (2, 1, x, -5).",
		},
		{
			// measured on 17.12 and 18.7: libxml's message, then the document around the error
			name:   "an XML document's error",
			detail: "line 1: Start tag expected, '<' not found\nalice@example.com plain text\n^",
			want:   "line 1: <redacted>",
		},
		{
			// measured on 17.12 and 18.7, under plpgsql.print_strict_params
			name:   "a function's variables at a strict failure",
			detail: "parameters: p = 'it''s alice', n = '530909'",
			want:   "parameters: p = '<redacted>', n = '<redacted>'",
		},
		{
			name:   "and its USING values",
			detail: "parameters: $1 = 'alice', $2 = NULL",
			want:   "parameters: $1 = '<redacted>', $2 = NULL",
		},
		{
			// measured on 17.12, under "invalid size"
			name:   "any other detail that ends on a quoted text after a colon",
			detail: `Invalid size unit: "parsecs".`,
			want:   `Invalid size unit: "<redacted>".`,
		},
		{name: "a quoted name inside a sentence stays", detail: `Column "id" is an identity column defined as GENERATED ALWAYS.`, want: `Column "id" is an identity column defined as GENERATED ALWAYS.`},
		{
			// measured on 17.12: an integrity violation raised with a DETAIL of its own
			name: "a key's value and a quoted value at the end, in no shape listed", sqlstate: "23505",
			detail: `Row (id)=(5309201) conflicts with policy: "alice"`,
			want:   `Row (id)=(<redacted>) conflicts with policy: "<redacted>"`,
		},
		{
			name:   "the same where the log gives no code",
			detail: `Row (id)=(5309201) conflicts with policy: "alice"`,
			want:   `Row (id)=(<redacted>) conflicts with policy: "<redacted>"`,
		},
		{
			name:   "a parenthesis in the quoted value does not end the key's",
			detail: `Row (id)=(5309201) conflicts with policy: "a)lice"`,
			want:   `Row (id)=(<redacted>) conflicts with policy: "<redacted>"`,
		},
		{
			name: "an integrity violation with only a quoted value at the end goes whole", sqlstate: "23514",
			detail: `Violates policy: "alice"`,
			want:   `<redacted>`,
		},
		{name: "a server's own explanation", sqlstate: "55006", detail: "There are 2 other sessions using the database.", want: "There are 2 other sessions using the database."},
		{name: "an application's own RAISE detail", sqlstate: "P0001", detail: "balance 99.50", want: "balance 99.50"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, redacted := redactDetail(tt.sqlstate, tt.detail, false)

			assert.Equal(t, tt.want, got)
			assert.Equal(t, strings.Count(tt.want, redactedValue), redacted)
		})
	}
}

func TestErrorsAndDeadlocksShareTheirRules(t *testing.T) {
	statement := "ERROR:  boom\nQUERY:  SELECT 'a'\nCONTEXT:  SQL statement \"SELECT 'a'\"\nSTATEMENT:  SELECT 'a'\n"

	errorsGot, errorsRedacted := NewErrors().tail.redaction.endedEvent([]byte(statement), logFormatStderr, endWhole)
	deadlocksGot, deadlocksRedacted := NewDeadlocks().tail.redaction.endedEvent([]byte(statement), logFormatStderr, endWhole)

	assert.Equal(t, string(errorsGot), string(deadlocksGot), "QUERY, CONTEXT and STATEMENT alike in both files")
	assert.Equal(t, 3, errorsRedacted)
	assert.Equal(t, errorsRedacted, deadlocksRedacted)
}

func TestErrorsAndDeadlocksInAnotherLanguageKeepOnlyTheirSQL(t *testing.T) {
	german := logSettings{lcMessages: "de_DE.UTF-8", read: true}
	errorRules := NewErrors().tail.redaction.(*logRedaction).inLanguage(german)
	deadlockRules := NewDeadlocks().tail.redaction.(*logRedaction).inLanguage(german)

	t.Run("stderr", func(t *testing.T) {
		body, matched, redacted := matchWritten(logFormatStderr, errorMatch, errorRules,
			ended(logFormatStderr, measuredGermanStderr))

		require.Equal(t, 1, matched, "FEHLER is no level the matcher knows, so its lines are read as part of the FATAL")
		assert.Equal(t,
			"2026-12-05 13:19:03.035 UTC [439] FATAL:  <redacted>\n"+
				"2026-12-05 13:19:03.035 UTC [439] DETAIL:  <redacted>\n"+
				"2026-12-05 13:19:05.111 UTC [452] DETAIL:  <redacted>\n",
			body, "the lines of other entries go with the field they were read into")
		assert.Equal(t, 3, redacted)
	})

	t.Run("jsonlog", func(t *testing.T) {
		body, matched, redacted := matchWritten(logFormatJSON, errorMatch, errorRules, measuredGermanJSON)

		require.Equal(t, 2, matched, "jsonlog writes the English level")

		records := strings.SplitAfter(measuredGermanJSON, "\n")
		assert.Equal(t, strings.NewReplacer(
			`"message":"doppelter Schlüsselwert verletzt Unique-Constraint »w22_p_pkey«"`, `"message":"<redacted>"`,
			`"detail":"Schlüssel »(id)=(77)« existiert bereits."`, `"detail":"<redacted>"`,
			`"context":"SQL-Anweisung »INSERT INTO w22_p VALUES (77, 'frame secret')«\nPL/pgSQL-Funktion inline_code_block Zeile 1 bei SQL-Anweisung"`,
			`"context":"<redacted>"`,
			`"statement":"DO $$ BEGIN INSERT INTO w22_p VALUES (77, 'frame secret'); INSERT INTO w22_p VALUES (77, 'frame secret'); END $$"`,
			`"statement":"DO $$<redacted>$$"`,
			`"message":"Passwort-Authentifizierung für Benutzer »postgres« fehlgeschlagen"`, `"message":"<redacted>"`,
			`"detail":"Verbindung stimmte mit Datei »/var/lib/postgresql/data/pg_hba.conf« Zeile 128 überein: »host all all all scram-sha-256«"`,
			`"detail":"<redacted>"`,
		).Replace(records[0]+records[1]), body,
			"the message, DETAIL and CONTEXT go whole, a SQL frame among them; the statement keeps its shape")
		assert.Equal(t, 6, redacted)
	})

	for _, stream := range []struct {
		format        logFormat
		log           string
		errorsMatched int
	}{
		{logFormatCSV, measuredGermanCSV, 1},
		{logFormatJSON, measuredGermanJSON, 2},
	} {
		t.Run(string(stream.format)+" deadlock", func(t *testing.T) {
			errorBody, matched, _ := matchWritten(stream.format, errorMatch, errorRules, stream.log)
			assert.Equal(t, stream.errorsMatched, matched,
				"jsonlog writes the English level; csvlog writes the German one, which is not matched")

			deadlock, matched, redacted := matchWritten(stream.format, deadlockMatch, deadlockRules, stream.log)
			require.Equal(t, 1, matched, "a deadlock is taken by its code")
			assert.Equal(t, 8, redacted, "the message, DETAIL, HINT and CONTEXT, and the four values in the statement")
			assert.Contains(t, deadlock, "UPDATE w22_dl SET v = v + <redacted> WHERE id = <redacted> AND '<redacted>' <> '<redacted>';")

			for _, body := range []string{errorBody, deadlock} {
				assert.NotContains(t, body, "secret")
				assert.NotContains(t, body, "»", "no German text is left outside the SQL")
				assert.NotContains(t, body, "Einzelheiten", "a HINT goes whole too")
			}
		})
	}
}

func TestErrorsRedactInTheLanguageTheirSettingsGive(t *testing.T) {
	const entry = "2026-12-05 10:00:00.000 UTC [7] ERROR:  invalid input syntax for type integer: \"abc secret\" at character 8\n" +
		"2026-12-05 10:00:00.000 UTC [7] STATEMENT:  SELECT 'abc secret'::int\n"

	const english = "2026-12-05 10:00:00.000 UTC [7] ERROR:  invalid input syntax for type integer: \"<redacted>\" at character 8\n" +
		"2026-12-05 10:00:00.000 UTC [7] STATEMENT:  SELECT '<redacted>'::int\n"

	const whole = "2026-12-05 10:00:00.000 UTC [7] ERROR:  <redacted>\n" +
		"2026-12-05 10:00:00.000 UTC [7] STATEMENT:  SELECT '<redacted>'::int\n"

	for _, tt := range []struct {
		lcMessages string
		want       string
	}{
		{"en_US.UTF-8", english},
		{"C", english},
		{"POSIX", english},
		{"English_United States.1252", english},
		{"de_DE.UTF-8", whole},
		{"", whole},
	} {
		t.Run(fmt.Sprintf("lc_messages=%q", tt.lcMessages), func(t *testing.T) {
			dir := newLogDir(t)
			dir.writeCurrentLogfiles("stderr log/postgresql-2026-08-15_100224.log")

			settings := dir.settings()
			settings.lcMessages = tt.lcMessages

			h := &tailHarness{t: t, collector: NewErrors(), q: deniedQuerier(settings)}
			h.nextText()

			dir.append(entry + unrelatedTraffic)

			assert.Equal(t, tt.want, h.nextText())
		})
	}
}

func TestErrorsReplaceEveryFieldButTheSQLUntilTheirSettingsAreRead(t *testing.T) {
	dir := newLogDir(t)

	settings := dir.settings()
	q := &fakeLogQuerier{
		settings:    settings,
		settingsErr: errors.New("ERROR: canceling statement due to statement timeout (SQLSTATE 57014)"),
		logfiles:    map[string]string{"": dir.path},
	}

	collector := NewErrors()
	h := &tailHarness{t: t, collector: collector, q: q}

	h.nextText()
	require.Equal(t, resolvedByFunction, collector.tail.source.resolvedBy, "the log is found without the settings")

	dir.append("2026-12-05 10:00:00.000 UTC [7] ERROR:  relation \"orders\" does not exist at character 15\n" + unrelatedTraffic)

	assert.Equal(t, "2026-12-05 10:00:00.000 UTC [7] ERROR:  <redacted>\n", h.nextText(),
		"a language not read is not known to be English")

	q.settingsErr = nil

	dir.append("2026-12-05 10:00:01.000 UTC [7] ERROR:  relation \"orders\" does not exist at character 15\n" + unrelatedTraffic)

	assert.Equal(t, "2026-12-05 10:00:01.000 UTC [7] ERROR:  relation \"orders\" does not exist at character 15\n",
		h.nextText(), "the next read has the settings, and the English rules keep a name")
}

func TestErrorsGoldenTranslated(t *testing.T) {
	for _, tt := range []struct {
		format  logFormat
		log     string
		golden  string
		entries int
	}{
		{logFormatJSON, measuredGermanJSON, "pg_errors_translated_jsonlog.txt", 2},
		{logFormatStderr, ended(logFormatStderr, measuredGermanStderr), "pg_errors_translated_stderr.txt", 1},
	} {
		t.Run(string(tt.format), func(t *testing.T) {
			collector := NewErrors()
			results := runLogGoldenWindowIn(t, "de_DE.UTF-8", collector, tt.format,
				"", []string{tt.log}, 20*time.Second, logGoldenClock(t, 2))

			require.Equal(t, StatusComplete, results[0].Status)

			artifact := artifactText(t, results[0])

			assert.NotContains(t, artifact, "secret")
			assert.NotContains(t, artifact, "»")

			assert.Equal(t, bloatGolden(t, tt.golden), artifact)
			assert.Equal(t, TailSummary{Read: true, Entries: tt.entries}, collector.Summary())
		})
	}
}
