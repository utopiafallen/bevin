//go:build linux

package prompt

// coreEnv — the UI + runtime-environment paragraph for a bevin built for
// Linux. It mirrors the backend this build runs (sandbox/linux.go): the
// user's container is Ubuntu 26.04 LTS, the exec shell is /bin/sh (POSIX
// sh, not bash), and the data directory is mounted at /data.
const coreEnv = coreUI + "\n" +
	`The environment tools (exec, interactive_exec, edit_file, the env_pty sessions) act on the user's private Linux container (Ubuntu 26.04 LTS): the shell is /bin/sh (POSIX sh) — POSIX paths and utilities, sh syntax (no bash-isms); /data is the data directory and exec's default working directory; check what is installed with command -v <name> before assuming it exists.`
