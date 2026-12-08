# pass.sh: helpers this pass's scenarios share, sourced at the end of lib.sh: the
# provoking a feature needs and the checks of its files. A helper every pass could use
# belongs in test/qa/template/lib.sh (or a lib-<kind>.sh there) instead.
#
# pass_setup and pass_teardown, where defined here, prepare and remove what every
# scenario shares and is slow to make, such as a test application built once. run.sh
# runs pass_setup once before its scenarios and pass_teardown once after them, also
# after Ctrl-C; a scenario run alone runs both around itself. pass_setup returns
# non-zero where it cannot prepare: run.sh then runs no scenario, and a scenario alone
# skips. What one scenario needs goes in that scenario's setup and teardown instead.
#
#   pass_setup() { ...; }
#   pass_teardown() { ...; }
#
# A pass whose scenarios run the agent inside a container (agent_run --container) sets
# QA_LINUX_YC=yes here, so bin/ holds bin/linux/yc too.
