//go:build !darwin && !linux

package agentsession

type osProcs struct{}

func (osProcs) parent(int) (int, int64, string, error) {
	return 0, 0, "", errUnsupported
}

func processBootID() string {
	return ""
}

func processPIDNamespace() string {
	return ""
}

func processBootSession() string {
	return ""
}
