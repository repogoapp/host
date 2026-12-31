package syscmd

import "golang.org/x/sys/unix"

// MacOSVersion reads the product version without starting a subprocess.
func MacOSVersion() string {
	v, _ := unix.Sysctl("kern.osproductversion")
	return v
}
