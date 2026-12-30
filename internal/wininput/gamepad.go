package wininput

// GamepadStatus reports local runtime availability only. It never grants a
// session permission to create a virtual target or drive physical motors.
type GamepadStatus struct {
	Available bool
	Reason    string
}

const ViGEmBusNotInstalled = "vigembus_not_installed"
