package session

import "gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"

func BundleAppConfigEnv(stateDir, projectDir, proxyCAPath string, env []string, warnf func(string, ...any)) ([]string, error) {
	appDir, err := pm.BundleJobAppConfig(stateDir, projectDir, proxyCAPath, env, warnf)
	if err != nil || appDir == "" {
		return nil, err
	}
	return []string{"BUNDLE_APP_CONFIG=" + appDir}, nil
}
