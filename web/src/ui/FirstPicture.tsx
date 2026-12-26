import { useEffect, useRef, useState } from 'preact/hooks';

/** A video's first picture. There can be hundreds of videos in a list, so it loads once it comes into view.
 * Safari shows it only when asked for a moment in the video. */
export function FirstPicture({ url, label }: { url: string; label?: string }) {
  const at = useRef<HTMLVideoElement>(null);
  const [seen, setSeen] = useState(false);
  useEffect(() => {
    const look = new IntersectionObserver(entries => { if (entries.some(e => e.isIntersecting)) { setSeen(true); look.disconnect(); } }, { rootMargin: '200px' });
    look.observe(at.current!);
    return () => look.disconnect();
  }, []);
  return <video ref={at} src={seen ? `${url}#t=0.001` : undefined} preload="metadata" muted playsInline aria-label={label} aria-hidden={!label} />;
}
