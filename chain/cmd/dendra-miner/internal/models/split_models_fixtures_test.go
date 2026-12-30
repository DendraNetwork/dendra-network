package models

func MakePlan(w Wish, r Registry, max uint64) Plan { return makePlan(w, r, max, nil, nil) }
