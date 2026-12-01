//go:build windows

package prompt

// coreEnv — the UI + runtime-environment paragraph for a bevin built for
// Windows. It mirrors the backend this build runs (sandbox/windows.go):
// the user's container is Windows Server LTSC, the exec shell is cmd.exe,
// and the data directory is mounted at C:\data.
const coreEnv = coreUI + "\n" +
	`The environment tools (exec, interactive_exec, edit_file, the env_pty sessions) act on the user's private Windows container: the shell is cmd.exe — backslash Windows paths, cmd.exe syntax (dir/type, && not ;, python or py not python3), no POSIX utilities or paths; C:\data is the data directory and exec's default working directory; check what is installed with where <name> before assuming it exists.`
