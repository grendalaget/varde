export function timeAgo(ms?: number | null): string {
  if (!ms) return "never";
  const s = Math.round((Date.now() - ms) / 1000);
  if (s < 5) return "just now";
  if (s < 60) return `${s}s ago`;
  const m = Math.round(s / 60);
  if (m < 60) return `${m} min ago`;
  const h = Math.round(m / 60);
  if (h < 48) return `${h} h ago`;
  return `${Math.round(h / 24)} days ago`;
}

export function dateTime(ms?: number | null): string {
  if (!ms) return "-";
  return new Date(ms).toLocaleString();
}

export function bytes(n?: number | null): string {
  if (n == null) return "-";
  const u = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < u.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(v >= 10 || i === 0 ? 0 : 1)} ${u[i]}`;
}

export function ramAmount(mb: number): string {
  return `${mb.toLocaleString()} MB`;
}

export function rtt(us?: number | null): string {
  if (!us) return "";
  return `${Math.max(1, Math.round(us / 1000))} ms`;
}
