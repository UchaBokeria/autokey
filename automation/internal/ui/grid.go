// Image-grid solver leg: screenshot -> crop -> NopeCHA classify -> click
// cells -> VERIFY, inside the ~2min challenge lifetime. One attempt;
// the caller (solveGrid) retries up to 3, then refreshes. Shared with
// cmd/solve-grid (same helpers, thin CLI wrapper).
package ui

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
	"github.com/uchabokeria/autokey/automation/internal/nopecha"
)

// GridSolveAttempt runs one full image-challenge attempt: screenshot,
// crop, classify, click, VERIFY. Shared by the Flow and cmd/solve-grid.
func GridSolveAttempt(ctx context.Context, s *cdp.Session, key, shotDir string) error {
	prompt, err := gridPrompt(ctx, s)
	if err != nil {
		return err
	}
	shotPath := filepath.Join(shotDir, "grid-attempt.png")
	if err := s.Screenshot(ctx, shotPath); err != nil {
		return fmt.Errorf("shot: %w", err)
	}
	grid, size, err := cropGridFile(shotPath)
	if err != nil {
		return fmt.Errorf("crop: %w", err)
	}
	mask, err := nopecha.SolveGrid(ctx, key, prompt, size, grid)
	if err != nil {
		return fmt.Errorf("nopecha: %w", err)
	}
	coords, err := gridCellCoords(ctx, s, mask)
	if err != nil {
		return fmt.Errorf("coords: %w", err)
	}
	for _, c := range coords {
		if err := s.HoverClick(ctx, c[0], c[1]); err != nil {
			return fmt.Errorf("click: %w", err)
		}
		time.Sleep(1200 * time.Millisecond)
	}
	if err := clickGridVerify(ctx, s); err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	time.Sleep(12 * time.Second)
	t, _ := s.EvalString(ctx, "document.body.innerText.slice(0,300)")
	low := strings.ToLower(t)
	if strings.Contains(low, "select all") || strings.Contains(low, "squares with") {
		return fmt.Errorf("challenge still present (new grid?)")
	}
	if strings.Contains(low, "expired") {
		return fmt.Errorf("challenge expired mid-solve")
	}
	return nil
}

// gridPrompt reads the challenge prompt from top DOM. Empty prompt = no
// live grid (nested frames are opaque, so absence is the signal).
func gridPrompt(ctx context.Context, s *cdp.Session) (string, error) {
	prompt, err := s.EvalString(ctx, `(function(){
	  var t=document.body.innerText||'';
	  var m=t.match(/Select all (images|squares) with ([\s\S]{1,60}?)(Click verify|If there)/);
	  if(m)return ('Select all images with '+m[2].replace(/\s+/g,' ').trim().replace(/\.$/,'')+'.');
	  var m2=t.match(/Select all images with a?\s*([a-z ]{2,30})/i);
	  if(m2)return ('Select all images with '+m2[1].trim().replace(/\.$/,'')+'.');
	  return '';
	})()`)
	if err != nil {
		return "", fmt.Errorf("prompt read: %w", err)
	}
	if prompt == "" {
		t, _ := s.EvalString(ctx, "document.body.innerText.slice(0,120)")
		return "", fmt.Errorf("no live grid (at %.120s)", t)
	}
	return prompt, nil
}

// cropGridFile finds the blue prompt header + image grid in a screenshot
// and returns grid PNG bytes + size ("3x3"/"4x4").
func cropGridFile(shotPath string) ([]byte, string, error) {
	f, err := os.Open(shotPath)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		return nil, "", err
	}
	b := img.Bounds()
	W, H := b.Dx(), b.Dy()
	headerTop, headerBot := -1, -1
	for y := 0; y < H; y += 2 {
		blue := 0
		for x := 0; x < W; x += 4 {
			r, _, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			if bl > 0x9000 && r < 0x6000 {
				blue++
			}
		}
		if blue > W/4/3 {
			if headerTop < 0 {
				headerTop = y
			}
			headerBot = y
		}
	}
	if headerTop < 0 {
		return nil, "", fmt.Errorf("no blue header found")
	}
	midY := (headerTop + headerBot) / 2
	x0, x1 := -1, -1
	for x := 0; x < W; x++ {
		r, _, bl, _ := img.At(b.Min.X+x, b.Min.Y+midY).RGBA()
		if bl > 0x9000 && r < 0x6000 {
			if x0 < 0 {
				x0 = x
			}
			x1 = x
		}
	}
	if x1-x0 < 50 {
		return nil, "", fmt.Errorf("header too narrow")
	}
	boxW := x1 - x0
	gridTop := headerBot + 4
	gridBot := gridTop
	for y := gridTop; y < H; y += 2 {
		nonWhite := 0
		for x := x0; x <= x1; x += 6 {
			r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			if r < 0xE000 || g < 0xE000 || bl < 0xE000 {
				nonWhite++
			}
		}
		if nonWhite < (x1-x0)/6/4 {
			break
		}
		gridBot = y
	}
	gridH := gridBot - gridTop
	if gridH < 50 {
		return nil, "", fmt.Errorf("grid too short")
	}
	n := 3
	for _, cand := range []int{4, 3} {
		if abs(boxW/cand-gridH/cand) < abs(boxW/n-gridH/n) {
			n = cand
		}
	}
	size := fmt.Sprintf("%dx%d", n, n)
	crop := image.NewRGBA(image.Rect(0, 0, x1-x0+1, gridBot-headerTop))
	for y := headerTop; y < gridBot; y++ {
		for x := x0; x <= x1; x++ {
			crop.Set(x-x0, y-headerTop, img.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, crop); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), size, nil
}

// gridCellCoords maps the row-major mask to page coords via the live
// outer frame rect + header/grid fractions.
func gridCellCoords(ctx context.Context, s *cdp.Session, mask []bool) ([][2]int, error) {
	n := 3
	if len(mask) == 16 {
		n = 4
	}
	v, err := s.Evaluate(ctx, `var f=document.querySelector('iframe'); if(!f)null; else {var r=f.getBoundingClientRect(); JSON.stringify([Math.round(r.x),Math.round(r.y),Math.round(r.width),Math.round(r.height)])}`)
	if err != nil || v == nil {
		return nil, fmt.Errorf("frame rect: %v", err)
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 4 {
		return nil, fmt.Errorf("frame rect shape")
	}
	fx := arr[0].(float64)
	fy := arr[1].(float64)
	fw := arr[2].(float64)
	fh := arr[3].(float64)
	pad := 0.02
	gx0, gy0 := fx+fw*pad, fy+fh*0.30
	gw, gh := fw*(1-2*pad), fh*(0.93-0.30)
	var out [][2]int
	for i, hit := range mask {
		if !hit {
			continue
		}
		c, r := i%n, i/n
		x := gx0 + gw*(float64(c)+0.5)/float64(n)
		y := gy0 + gh*(float64(r)+0.5)/float64(n)
		out = append(out, [2]int{int(x), int(y)})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("empty mask (skip-grid?)")
	}
	return out, nil
}

// checkboxCoords finds the "I'm not a robot" checkbox center. The Meta
// variant renders it in a same-origin frame/element (NOT a google.com
// iframe), so DOM search covers the top document: checkbox input, the
// recaptcha-anchor element, or the text's nearest clickable ancestor.
func checkboxCoords(ctx context.Context, s *cdp.Session) (int, int, error) {
	v, err := s.Evaluate(ctx, `(function(){
	  function norm(t){return (t||'').replace(/\s+/g,' ').trim().toLowerCase()}
	  function vis(e){var r=e.getBoundingClientRect();return r.width>2&&r.height>2}
	  function center(e){var r=e.getBoundingClientRect();return [Math.round(r.x+r.width/2),Math.round(r.y+r.height/2)]}
	  var cb=document.querySelector('.recaptcha-checkbox, #recaptcha-anchor, input[type=checkbox]');
	  if(cb&&vis(cb))return center(cb);
	  var els=Array.from(document.querySelectorAll('*'));
	  for(var i=0;i<els.length;i++){
	    if(norm(els[i].innerText)==="i'm not a robot"||norm(els[i].innerText)==='i am not a robot'){
	      var e=els[i], p=e;
	      for(var d=0;d<4&&p;d++){p=p.parentElement;if(p&&(p.tagName==='LABEL'||p.tagName==='BUTTON'||p.getAttribute('role')==='checkbox')){if(vis(p))return center(p);}}
	      if(vis(e))return center(e);
	    }
	  }
	  return null;
	})()`)
	if err != nil {
		return 0, 0, err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		t, _ := s.EvalString(ctx, "document.body.innerText.slice(0,160)")
		return 0, 0, fmt.Errorf("no checkbox found (at %.160s)", t)
	}
	return int(arr[0].(float64)), int(arr[1].(float64)), nil
}

func clickGridVerify(ctx context.Context, s *cdp.Session) error {
	v, err := s.Evaluate(ctx, `(function(){
	  var els=[...document.querySelectorAll('*')].filter(e=>/^(VERIFY|SKIP)$/.test((e.innerText||'').trim()));
	  var vis=els.filter(e=>{var r=e.getBoundingClientRect(); return r.width>40&&r.height>15});
	  if(!vis.length)return null;
	  var r=vis[0].getBoundingClientRect();
	  return [Math.round(r.x+r.width/2),Math.round(r.y+r.height/2)];
	})()`)
	if err != nil || v == nil {
		return fmt.Errorf("verify button: %v", err)
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		return fmt.Errorf("verify button shape")
	}
	x, y := int(arr[0].(float64)), int(arr[1].(float64))
	return s.HoverClick(ctx, x, y)
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
