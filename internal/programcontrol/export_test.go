package programcontrol

// ControlCount returns how many Program Channels hold ownership state.
func ControlCount(service *Service) int {
	service.mu.Lock()
	defer service.mu.Unlock()
	return len(service.controls)
}
