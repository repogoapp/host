package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/rpc/pairing"
)

func printPairingQR(ctx context.Context, payload, pairHost string, reusable bool) error {
	invite, err := device.DecodeInvite(payload)
	if err != nil {
		return err
	}

	pairingCode, err := device.ParkInvite(pairHost, payload, invite, reusable)
	if err != nil {
		return fmt.Errorf("register pairing code at %s: %w", pairHost, err)
	}
	expires := time.UnixMilli(invite.ExpiresAt)
	if reusable {
		return printCode(pairHost, pairingCode, "any number of devices until "+expires.Format("Jan 2 15:04 MST"))
	}
	return printCode(pairHost, pairingCode, expiresIn(invite))
}

// printDirectQR shows a code the phone redeems at this machine itself: its
// address follows the code, and nothing is sent to pairHost, whose link only
// opens the app.
func printDirectQR(begun pairing.BeginResult, pairHost string) error {
	invite, err := device.DecodeInvite(begun.QR)
	if err != nil {
		return err
	}
	return printCode(pairHost, begun.Code, expiresIn(invite))
}

func expiresIn(invite device.Invite) string {
	return fmt.Sprintf("expires in %v", time.Until(time.UnixMilli(invite.ExpiresAt)).Round(time.Second))
}

func printCode(pairHost, pairingCode, lasts string) error {
	link := device.CodeLink(pairHost, pairingCode)
	code, err := qrcode.New(link, qrcode.Medium)
	if err != nil {
		return err
	}
	fmt.Print("\n" + terminalQR(code))
	fmt.Printf("  Scan with Camera    %s\n", lasts)
	fmt.Printf("  Code    %s\n", pairingCode)
	fmt.Printf("  Link    %s\n\n", link)
	return nil
}

// pairReusable opens a reusable invite for days ("14d") or hours ("36h"), or
// ends it ("off"). Devices that joined with it stay paired either way.
func pairReusable(ctx context.Context, arg, pairHost string) error {
	if arg == "off" {
		if err := call(ctx, "pair.reusable_revoke", nil, nil); err != nil {
			return err
		}
		fmt.Println("Reusable invite ended. Devices that joined with it stay paired.")
		return nil
	}
	hours, err := reusableHours(arg)
	if err != nil {
		return err
	}
	var result struct {
		QR string `json:"qr"`
	}
	if err := call(ctx, "pair.reusable", map[string]int{"hours": hours}, &result); err != nil {
		return err
	}
	return printPairingQR(ctx, result.QR, pairHost, true)
}

func reusableHours(arg string) (int, error) {
	unit := map[string]int{"d": 24, "h": 1}[arg[len(arg)-1:]]
	n, err := strconv.Atoi(arg[:len(arg)-1])
	if unit == 0 || err != nil || n <= 0 {
		return 0, fmt.Errorf("--reusable takes days or hours, such as 14d or 36h, or off")
	}
	return n * unit, nil
}

// terminalQR draws dark modules on a white field with an explicit quiet zone,
// whatever the terminal theme. Camera reads an inverted code slowly and a code
// with no border hardly at all; an in-app scanner forgives both, Camera does not.
func terminalQR(code *qrcode.QRCode) string {
	const quiet = 2 // modules of white on every side; two rows is four modules tall
	bits := code.Bitmap()
	// Terminal.app's block glyphs stop short of the line height and leave seams
	// Camera can't read past, so paint background colour instead: one module per
	// line, two spaces wide. Bitmap's own four-module border is the quiet zone.
	if os.Getenv("TERM_PROGRAM") == "Apple_Terminal" {
		const dark, light, off = "\x1b[40m", "\x1b[107m", "\x1b[0m"
		var b strings.Builder
		for _, row := range bits {
			b.WriteString("  ")
			for _, bit := range row {
				if bit {
					b.WriteString(dark + "  ")
				} else {
					b.WriteString(light + "  ")
				}
			}
			b.WriteString(off + "\n")
		}
		return b.String()
	}
	// Bitmap already includes go-qrcode's own four-module border; pad to a
	// whole cell row and paint it explicitly so the theme cannot swallow it.
	rows := make([][]bool, 0, len(bits)+2*quiet)
	width := len(bits[0]) + 2*quiet
	blank := make([]bool, width)
	for i := 0; i < quiet; i++ {
		rows = append(rows, blank)
	}
	for _, r := range bits {
		row := make([]bool, 0, width)
		row = append(row, blank[:quiet]...)
		row = append(row, r...)
		row = append(row, blank[:quiet]...)
		rows = append(rows, row)
	}
	for i := 0; i < quiet; i++ {
		rows = append(rows, blank)
	}
	if len(rows)%2 == 1 {
		rows = append(rows, blank)
	}

	const on, off = "\x1b[30;107m", "\x1b[0m" // black on bright white
	var b strings.Builder
	for y := 0; y < len(rows); y += 2 {
		b.WriteString("  " + on)
		for x := 0; x < width; x++ {
			top, bottom := rows[y][x], rows[y+1][x]
			switch {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteString(off + "\n")
	}
	return b.String()
}
