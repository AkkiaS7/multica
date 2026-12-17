package agent

import "strings"

// PrestartUnsetEnvKey carries, in Config.Env, the newline-separated names the
// daemon's prestart script removed. mergeEnv drops them from the inherited
// daemon environment and never passes the key itself to the child. The
// MULTICA_ prefix keeps it out of reach of custom_env (daemon blocklist).
const PrestartUnsetEnvKey = "MULTICA_PRESTART_UNSET"

func prestartUnsetKeys(extra map[string]string) map[string]bool {
	raw := extra[PrestartUnsetEnvKey]
	if raw == "" {
		return nil
	}
	keys := make(map[string]bool)
	for _, k := range strings.Split(raw, "\n") {
		if k != "" {
			keys[k] = true
		}
	}
	return keys
}
