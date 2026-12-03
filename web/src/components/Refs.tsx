// Pull request references: the title links straight to GitHub, and owner/repo#number is shown in
// monospace as its own link.
export function PRRef({ owner, repo, number, url }: { owner: string; repo: string; number: number; url: string }) {
  return (
    <a className="ref" href={url} target="_blank" rel="noreferrer">
      {owner}/{repo}#{number}
    </a>
  );
}

export function PRTitle({ title, url }: { title: string; url: string }) {
  return (
    <a className="text-white/90 hover:text-accent" href={url} target="_blank" rel="noreferrer">
      {title || "Untitled pull request"}
    </a>
  );
}

export function Sha({ sha }: { sha: string }) {
  return sha ? <span className="font-mono text-[12px] text-white/50">{sha.slice(0, 7)}</span> : null;
}

export function Ago({ at }: { at?: string | null }) {
  if (!at) return <span className="text-white/30">never</span>;
  const d = new Date(at);
  const s = Math.round((Date.now() - d.getTime()) / 1000);
  const text =
    s < 60 ? "just now" : s < 3600 ? `${Math.floor(s / 60)} min ago` : s < 86400 ? `${Math.floor(s / 3600)} h ago` : `${Math.floor(s / 86400)} d ago`;
  return (
    <time dateTime={at} title={d.toLocaleString()} className="whitespace-nowrap text-white/45">
      {text}
    </time>
  );
}
