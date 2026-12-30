package tune

func (s Settings) Equal(o Settings) bool {
	if s.NumThread != o.NumThread || (s.NumGPU == nil) != (o.NumGPU == nil) {
		return false
	}
	return s.NumGPU == nil || *s.NumGPU == *o.NumGPU
}
