package fit

type Table = []Entry

func (s Settings) KVCeilingMB() uint64 {
	return KVMB(s.ContextTokens, s.NumParallel, "f16")
}
