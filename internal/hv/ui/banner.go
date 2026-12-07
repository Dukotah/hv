package ui

import "strings"

// The wordmark.
//
// Neither of these was drawn for hv: both are "hv" set in a stock FIGlet font,
// rendered from the font files that ship with pyfiglet. Lettering that
// thousands of terminals have already displayed is lettering known to line up.
//
//   - bannerBlock is the FIGlet font "ANSI Shadow". It needs box-drawing
//     glyphs, so it is used only inside the Console, where the terminal is
//     already drawing them for every pane border.
//   - BannerASCII is the FIGlet font "Slant" (Glenn Chappell, 1993). It is
//     seven-bit ASCII and safe to print anywhere, which is why `hv help` uses
//     it: a legacy Windows console decodes plain stdout in its own code page.
var bannerBlock = []string{
	`██╗  ██╗██╗   ██╗`,
	`██║  ██║██║   ██║`,
	`███████║██║   ██║`,
	`██╔══██║╚██╗ ██╔╝`,
	`██║  ██║ ╚████╔╝ `,
	`╚═╝  ╚═╝  ╚═══╝  `,
}

// BannerASCII is the wordmark for plain output.
const BannerASCII = `    __
   / /_ _   __
  / __ \ | / /
 / / / / |/ /
/_/ /_/|___/
`

// bannerTagline sits under the wordmark.
const bannerTagline = "one terminal for all your agents"

// bannerMinHeight is the shortest window the banner is drawn in. Below it the
// rows belong to the agent list: a logo that pushes a waiting agent off the
// screen has its priorities backwards.
const (
	bannerMinHeight = 32
	bannerMinWidth  = 60
)

// renderBanner returns the wordmark block for the top of the Console, or ""
// when the window is too small to spare the rows.
func renderBanner(width, height int) string {
	if height < bannerMinHeight || width < bannerMinWidth {
		return ""
	}
	out := make([]string, 0, len(bannerBlock)+2)
	out = append(out, "")
	for i, l := range bannerBlock {
		line := styTitle.Render("  " + l)
		if i == 2 {
			line += styDim.Render("  " + truncate(bannerTagline, width-len([]rune(l))-4))
		}
		out = append(out, line)
	}
	out = append(out, "")
	return strings.Join(out, "\n")
}
