package modal

import (
	"context"
	"fmt"
	"strings"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
)

// captchaImageB64 extracts the DISPLAYED captcha image via canvas.
// CRITICAL (verified live): re-fetching img.src returns a DIFFERENT
// word each time — Google's Captcha endpoint serves a fresh image per
// request, so the solver must read the exact <img> the page shows.
// The img is same-origin, so canvas is not tainted.
func captchaImageB64(ctx context.Context, s *cdp.Session) (string, error) {
	v, err := s.Evaluate(ctx, `(async () => {
	  const img = Array.from(document.querySelectorAll('img')).find(i => /Captcha/.test(i.src) && (i.complete || i.naturalWidth > 0));
	  if (!img) return 'ERR:no-img';
	  const c = document.createElement('canvas');
	  c.width = img.naturalWidth; c.height = img.naturalHeight;
	  c.getContext('2d').drawImage(img, 0, 0);
	  const data = c.toDataURL('image/png');
	  return data.split(',')[1];
	})()`)
	if err != nil {
		return "", err
	}
	str, _ := v.(string)
	if str == "" || strings.HasPrefix(str, "ERR:") {
		return "", fmt.Errorf("captcha image: %s", str)
	}
	return str, nil
}

// typeCaptchaAnswer focuses the captcha response input and types the
// answer with real key events.
func typeCaptchaAnswer(ctx context.Context, s *cdp.Session, ans string) error {
	v, err := s.Evaluate(ctx, `(function(){
	  const ins = Array.from(document.querySelectorAll('input')).filter(i => i.offsetParent);
	  const capIn = ins.find(i => /text you hear/i.test((i.getAttribute('aria-label')||'') + (i.placeholder||'')));
	  if (!capIn) return false;
	  capIn.focus(); capIn.value='';
	  return true;
	})()`)
	if err != nil {
		return err
	}
	if b, _ := v.(bool); !b {
		return fmt.Errorf("captcha input not found")
	}
	return typeKeys(ctx, s, ans)
}
