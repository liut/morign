package convo

// Terminal 报告轮次是否已终态。
func (z TurnStatus) Terminal() bool {
	switch z {
	case TurnStatusSucceeded, TurnStatusFailed, TurnStatusCancelled, TurnStatusInterrupted:
		return true
	default:
		return false
	}
}
