package config

func NetworkEnv(settingsPath, networkDir string, getenv func(string) string) (map[string]string, error) {
	r, err := ResolveVerbNetwork(settingsPath, networkDir, getenv)
	return r.Env, err
}
