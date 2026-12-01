//go:build !linux && !windows

package prompt

// coreEnv — platforms with no container backend register no environment
// tools, so the paragraph is the UI line only (no runtime-environment
// note).
const coreEnv = coreUI
