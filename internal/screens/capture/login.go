package capture

// submitLogin runs on the input loop, so another input can't split the
// password from Return. Stop even mid-password if the session changes.
func submitLogin(password string, ready func() bool, key func(uint32, bool) error) (bool, error) {
	for _, r := range password + "\n" {
		if !ready() {
			return false, nil
		}
		k := Keysym(r)
		if err := key(k, true); err != nil {
			return false, err
		}
		if err := key(k, false); err != nil {
			return false, err
		}
	}
	return true, nil
}
