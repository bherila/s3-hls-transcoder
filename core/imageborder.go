package core

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Solid-border detection for images (IMAGE_BORDER_DETECTION). Many uploads
// carry a frame of one flat colour around the picture: a screen capture of a
// letterboxed video, a photo matted in white, a picture pasted onto a canvas.
// The imagehasher measures such borders and records the picture inside them
// in the image mapping; the app decides whether to crop when it displays the
// image. Nothing here modifies an image.
//
// ImageMagick (already in the imagehasher image, where the PDQ tool uses it
// to decode) turns the source upright (EXIF orientation), flattens any
// transparency onto white and shrinks it to at most imageBorderAnalysisEdge
// pixels; the decision below works on those pixels.
//
// The rules are conservative, because an image has no other frames to vote
// with: a "border" must be
//   - flat: at least 98% of every one of its lines within a small tolerance of
//     the colour of its outermost line, so gradients such as a sky fail it;
//   - paired: borders come in opposite pairs (top and bottom, left and right)
//     of the same colour, as letterboxes, pillarboxes and mats do. A single
//     flat edge, like a sky or a wall, is left alone;
//   - sharply ended: within a few lines of where it stops being flat, at
//     least half of a line must clearly differ from it, with the lines in
//     between still mostly border colour (bar a line or two of resampling
//     ringing); the border ends at that line. A gradient fails this. A subject on a plain background (whose
//     first differing line differs only where the subject is) is left alone;
//   - thick enough (1% and 3 analysis pixels), leaving at least 20% of the
//     image in each dimension.

// ImageBorderDetectorVersion identifies the rules above. Mappings measured by
// an older detector are measured again.
const ImageBorderDetectorVersion = 1

const (
	imageBorderAnalysisEdge = 2048
	// imageBorderTolerance is the largest per-channel difference (0..255) from
	// the border colour that still counts as border.
	imageBorderTolerance = 12
	// imageBorderUniform is the share of a line that must be border colour.
	imageBorderUniform = 0.98
	// imageBorderEdgeShare is the share of a line past the border that must
	// clearly (more than twice the tolerance) differ from it, within
	// imageBorderEdgeLines lines of where the border stops being flat (JPEG's
	// 8x8 blocks, 16x16 for chroma, smear an edge over up to 16 lines). The
	// lines in between must still be mostly border colour.
	imageBorderEdgeShare = 0.5
	imageBorderEdgeLines = 16
	// imageBorderMaxAmbiguous is how many lines in that stretch may be
	// neither (resampling ringing).
	imageBorderMaxAmbiguous = 2
	imageBorderMinPixels    = 3
	imageBorderMinShare     = 0.01
	imageBorderMinKeep      = 0.2
)

// ImageBorder records a border measurement in an image mapping (`border`).
type ImageBorder struct {
	DetectorVersion int `json:"detectorVersion"`
	// Width/Height are the upright image size (EXIF orientation applied) that
	// Crop refers to.
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
	// Crop is the picture inside the border, or null when there is no border
	// worth removing (or the image could not be measured).
	Crop *CropBox `json:"crop"`
	// Error says why the image could not be measured. A measurement that
	// failed is not retried until the detector version changes.
	Error string `json:"error,omitempty"`
	// PDQHash/Quality are the PDQ hash of the picture inside the border
	// (Crop), hashed as the mapping's own pdqHash is, so that a bordered
	// image matches the same picture without its border. Set only with a
	// Crop.
	PDQHash string `json:"pdqHash,omitempty"`
	Quality *int   `json:"quality,omitempty"`
	// PDQError says why the picture inside the border could not be hashed.
	// Like Error, it is not retried until the detector version changes.
	PDQError string `json:"pdqError,omitempty"`
}

// needsPDQ reports whether a measurement has a crop whose picture has not
// been hashed yet (nor failed to be).
func (b *ImageBorder) needsPDQ() bool {
	return b.Crop != nil && b.PDQHash == "" && b.PDQError == ""
}

var (
	imageMagickOnce sync.Once
	imageMagickPath string
)

var imageMagickCandidates = []string{"/usr/bin/convert", "/usr/local/bin/convert", "/usr/local/bin/magick", "/usr/bin/magick"}

// ImageMagickAvailable reports whether the ImageMagick binary that border
// detection runs (IMAGEMAGICK_PATH, a known location or `convert` on PATH)
// exists and can be executed.
func ImageMagickAvailable() bool { return runnable(findImageMagick()) }

// runnable reports whether path names an executable file. A bare name is
// looked up on PATH; a path is checked as it is, execute permission included.
func runnable(path string) bool {
	_, err := exec.LookPath(path)
	return err == nil
}

func findImageMagick() string {
	imageMagickOnce.Do(func() {
		imageMagickPath = resolveBinary("IMAGEMAGICK_PATH", imageMagickCandidates, "convert")
	})
	return imageMagickPath
}

// rgbImage is 8-bit RGB pixels, row-major.
type rgbImage struct {
	w, h int
	pix  []byte
}

func (m *rgbImage) at(x, y int) [3]byte {
	i := (y*m.w + x) * 3
	return [3]byte{m.pix[i], m.pix[i+1], m.pix[i+2]}
}

// DetectImageBorder measures the solid border of a local image file. It
// returns an error only when the image cannot be decoded or ctx ends.
func DetectImageBorder(ctx context.Context, input, workDir string) (*ImageBorder, error) {
	sizePath := filepath.Join(workDir, "border-size.txt")
	defer os.Remove(sizePath)
	resize := fmt.Sprintf("%dx%d>", imageBorderAnalysisEdge, imageBorderAnalysisEdge)
	cmd := exec.CommandContext(ctx, findImageMagick(), input+"[0]",
		"-auto-orient",
		// After -auto-orient, which needs the EXIF orientation: keeps
		// comments and other metadata out of the PPM header.
		"-strip",
		"-format", "%w %h", "-write", "info:"+sizePath,
		"-resize", resize,
		"-background", "white", "-alpha", "remove", "-alpha", "off",
		"-colorspace", "sRGB", "-depth", "8", "ppm:-")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("imagemagick decode failed: %w\nstderr: %s", err, tail(stderr.String(), 1000))
	}
	var width, height int
	size, err := os.ReadFile(sizePath)
	if err != nil {
		return nil, fmt.Errorf("imagemagick wrote no size: %w", err)
	}
	if _, err := fmt.Sscanf(strings.TrimSpace(string(size)), "%d %d", &width, &height); err != nil || width <= 0 || height <= 0 {
		return nil, fmt.Errorf("imagemagick size %q unreadable", size)
	}
	img, err := readPPM(&stdout)
	if err != nil {
		return nil, err
	}
	return &ImageBorder{
		DetectorVersion: ImageBorderDetectorVersion,
		Width:           width, Height: height,
		Crop: scaleBorderCrop(decideImageBorder(img), img.w, img.h, width, height),
	}, nil
}

// readPPM parses a binary (P6) 8-bit PPM. Header comments (`#` to the end
// of the line) are skipped, as netpbm allows.
func readPPM(r io.Reader) (*rgbImage, error) {
	br := bufio.NewReader(r)
	var fields [4]string
	for i := range fields {
		tok, err := ppmHeaderToken(br)
		if err != nil {
			return nil, fmt.Errorf("reading PPM header: %w", err)
		}
		fields[i] = tok
	}
	w, errW := strconv.Atoi(fields[1])
	h, errH := strconv.Atoi(fields[2])
	maxVal, errM := strconv.Atoi(fields[3])
	if fields[0] != "P6" || errW != nil || errH != nil || errM != nil || maxVal != 255 || w <= 0 || h <= 0 {
		return nil, fmt.Errorf("unsupported PPM header %q", strings.Join(fields[:], " "))
	}
	// ppmHeaderToken consumed the single whitespace byte after maxval.
	pix := make([]byte, w*h*3)
	if _, err := io.ReadFull(br, pix); err != nil {
		return nil, fmt.Errorf("reading PPM pixels: %w", err)
	}
	return &rgbImage{w: w, h: h, pix: pix}, nil
}

// ppmHeaderToken reads one whitespace-separated header token, skipping
// comments, and consumes the single whitespace byte that ends it.
func ppmHeaderToken(br *bufio.Reader) (string, error) {
	var tok []byte
	for {
		c, err := br.ReadByte()
		if err != nil {
			if err == io.EOF && len(tok) > 0 {
				return string(tok), nil
			}
			return "", err
		}
		switch {
		case c == '#':
			if _, err := br.ReadString('\n'); err != nil {
				return "", err
			}
			if len(tok) > 0 {
				return string(tok), nil
			}
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f':
			if len(tok) > 0 {
				return string(tok), nil
			}
		default:
			if len(tok) >= 16 {
				return "", fmt.Errorf("header token too long")
			}
			tok = append(tok, c)
		}
	}
}

// borderLine reads one line of the image: row (horizontal) or column
// (vertical) i, limited to positions [from, to).
func borderLine(m *rgbImage, horizontal bool, i, from, to int) [][3]byte {
	out := make([][3]byte, 0, to-from)
	for p := from; p < to; p++ {
		if horizontal {
			out = append(out, m.at(p, i))
		} else {
			out = append(out, m.at(i, p))
		}
	}
	return out
}

func medianColor(line [][3]byte) [3]byte {
	var c [3]byte
	vals := make([]int, len(line))
	for ch := 0; ch < 3; ch++ {
		for i, px := range line {
			vals[i] = int(px[ch])
		}
		sort.Ints(vals)
		c[ch] = byte(vals[len(vals)/2])
	}
	return c
}

func colorDiff(a, b [3]byte) int {
	d := 0
	for ch := 0; ch < 3; ch++ {
		v := int(a[ch]) - int(b[ch])
		if v < 0 {
			v = -v
		}
		d = max(d, v)
	}
	return d
}

func shareWithin(line [][3]byte, ref [3]byte, tol int, within bool) float64 {
	n := 0
	for _, px := range line {
		if (colorDiff(px, ref) <= tol) == within {
			n++
		}
	}
	return float64(n) / float64(len(line))
}

// sideBorder measures one side's border: lines at, inward from the edge, are
// read by line(k) (k = 0 is the outermost); depth is how many lines exist.
// It returns the border's thickness and colour, or 0 when the side has no
// border that ends sharply.
func sideBorder(line func(k int) [][3]byte, depth int) (int, [3]byte) {
	outer := line(0)
	ref := medianColor(outer)
	thick := 0
	for thick < depth && shareWithin(line(thick), ref, imageBorderTolerance, true) >= imageBorderUniform {
		thick++
	}
	if thick == 0 || thick == depth {
		return 0, ref
	}
	// Compression smears the last lines before the picture: they are still
	// mostly border but no longer flat. The border runs through them to the
	// first line that clearly differs, if one follows soon enough. A resize
	// can leave a line or two of ringing that is neither; more than that is a
	// gradual change (a gradient), not the edge of a border.
	ambiguous := 0
	for k := thick; k < min(depth, thick+imageBorderEdgeLines); k++ {
		l := line(k)
		if shareWithin(l, ref, 2*imageBorderTolerance, false) >= imageBorderEdgeShare {
			return k, ref
		}
		if shareWithin(l, ref, imageBorderTolerance, true) < imageBorderEdgeShare {
			if ambiguous++; ambiguous > imageBorderMaxAmbiguous {
				return 0, ref
			}
		}
	}
	return 0, ref
}

func thickEnough(thick, dim int) bool {
	return thick >= imageBorderMinPixels && float64(thick) >= imageBorderMinShare*float64(dim)
}

// pairedBorders keeps a pair of opposite borders only when both are thick
// enough and the same colour.
func pairedBorders(a int, aColor [3]byte, b int, bColor [3]byte, dim int) (int, int) {
	if !thickEnough(a, dim) || !thickEnough(b, dim) || colorDiff(aColor, bColor) > imageBorderTolerance {
		return 0, 0
	}
	return a, b
}

// decideImageBorder returns the picture inside the image's border, in the
// image's own pixels, or nil.
func decideImageBorder(m *rgbImage) *CropBox {
	if m == nil || m.w < 2 || m.h < 2 {
		return nil
	}
	top, topColor := sideBorder(func(k int) [][3]byte { return borderLine(m, true, k, 0, m.w) }, m.h)
	bottom, bottomColor := sideBorder(func(k int) [][3]byte { return borderLine(m, true, m.h-1-k, 0, m.w) }, m.h)
	top, bottom = pairedBorders(top, topColor, bottom, bottomColor, m.h)
	if top+bottom >= m.h {
		return nil
	}
	// Columns are read between the top and bottom borders, so a picture
	// boxed on all four sides (or pillarboxed inside a letterbox) is found.
	y0, y1 := top, m.h-bottom
	left, leftColor := sideBorder(func(k int) [][3]byte { return borderLine(m, false, k, y0, y1) }, m.w)
	right, rightColor := sideBorder(func(k int) [][3]byte { return borderLine(m, false, m.w-1-k, y0, y1) }, m.w)
	left, right = pairedBorders(left, leftColor, right, rightColor, m.w)
	// A pillarbox can hide thin bars above and below a narrow picture: across
	// the whole width the picture's first line was too short to count as an
	// edge. Look again between the side borders.
	if top == 0 && bottom == 0 && left+right > 0 {
		x0, x1 := left, m.w-right
		top, topColor = sideBorder(func(k int) [][3]byte { return borderLine(m, true, k, x0, x1) }, m.h)
		bottom, bottomColor = sideBorder(func(k int) [][3]byte { return borderLine(m, true, m.h-1-k, x0, x1) }, m.h)
		top, bottom = pairedBorders(top, topColor, bottom, bottomColor, m.h)
	}

	if top == 0 && bottom == 0 && left == 0 && right == 0 {
		return nil
	}
	box := CropBox{X: left, Y: top, Width: m.w - left - right, Height: m.h - top - bottom}
	if float64(box.Width) < imageBorderMinKeep*float64(m.w) || float64(box.Height) < imageBorderMinKeep*float64(m.h) {
		return nil
	}
	return &box
}

// scaleBorderCrop maps a crop found on the w×h analysis image onto the
// width×height original, rounding toward keeping more of the image.
func scaleBorderCrop(box *CropBox, w, h, width, height int) *CropBox {
	if box == nil {
		return nil
	}
	sx, sy := float64(width)/float64(w), float64(height)/float64(h)
	left, top := int(float64(box.X)*sx), int(float64(box.Y)*sy)
	right := int(float64(w-box.X-box.Width) * sx)
	bottom := int(float64(h-box.Y-box.Height) * sy)
	out := &CropBox{X: left, Y: top, Width: width - left - right, Height: height - top - bottom}
	if out.Width >= width && out.Height >= height {
		return nil
	}
	return out
}

// imageOrientationUndo is, for each ImageMagick orientation, the operation
// that turns the upright (-auto-orient) image back into the orientation its
// file stores.
var imageOrientationUndo = map[string][]string{
	"TopRight":    {"-flop"},
	"BottomRight": {"-rotate", "180"},
	"BottomLeft":  {"-flip"},
	"LeftTop":     {"-transpose"},
	"RightTop":    {"-rotate", "270"},
	"RightBottom": {"-transverse"},
	"LeftBottom":  {"-rotate", "90"},
}

// CropImageBorder writes the picture inside a measured border to a PNM file
// in workDir and returns its path. The image itself is not changed.
//
// The crop is cut from the upright image, the frame the border was measured
// in, and then turned back to the orientation the file stores: the PDQ tool
// decodes without applying EXIF orientation, so only then is the picture's
// hash comparable with pdqHash. PNM is what the PDQ tool decodes every image
// through (ImageMagick to PNM), so nothing else differs either.
func CropImageBorder(ctx context.Context, input, workDir string, border *ImageBorder) (string, error) {
	if border == nil || border.Crop == nil {
		return "", fmt.Errorf("no border to crop")
	}
	// The optional second hash must not decode a full-resolution image
	// beyond the worker budget, even if only a small part will be kept.
	const maxPixels = 32_000_000
	if border.Width <= 0 || border.Height <= 0 || border.Width > maxPixels/border.Height {
		return "", fmt.Errorf("border picture exceeds the pixel budget")
	}
	var orientation bytes.Buffer
	if _, err := runAnalysis(ctx, findImageMagick(), []string{"-ping", input + "[0]", "-format", "%[orientation]", "info:"}, &orientation, 1024); err != nil {
		return "", fmt.Errorf("imagemagick orientation failed: %w", err)
	}
	sizePath := filepath.Join(workDir, "border-picture-size.txt")
	defer os.Remove(sizePath)
	out := filepath.Join(workDir, "border-picture.pnm")
	c := border.Crop
	args := []string{"-limit", "memory", "256MiB", "-limit", "map", "256MiB", "-limit", "disk", "512MiB",
		input + "[0]", "-auto-orient", "-strip",
		"-format", "%w %h", "-write", "info:" + sizePath,
		"-crop", fmt.Sprintf("%dx%d+%d+%d", c.Width, c.Height, c.X, c.Y), "+repage"}
	args = append(args, imageOrientationUndo[strings.TrimSpace(orientation.String())]...)
	file, err := os.Create(out)
	if err != nil {
		return "", err
	}
	_, err = runAnalysis(ctx, findImageMagick(), append(args, "pnm:-"), file, maxBorderPicture)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(out)
		return "", fmt.Errorf("imagemagick crop failed: %w", err)
	}
	// The crop is in the measured frame's pixels: refuse any other frame.
	size, _ := os.ReadFile(sizePath)
	var width, height int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(size)), "%d %d", &width, &height); err != nil || width != border.Width || height != border.Height {
		os.Remove(out)
		return "", fmt.Errorf("upright image is %q, not the measured %dx%d", strings.TrimSpace(string(size)), border.Width, border.Height)
	}
	return out, nil
}
