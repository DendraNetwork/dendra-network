package engine

import "time"

func (e *Engine) Answer(prompt string, limit int, bound time.Duration) (string, int, int, error) {
	return e.AnswerLive(prompt, limit, bound, nil)
}
