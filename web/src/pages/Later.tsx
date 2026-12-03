export function LaterPage({ title, stage }: { title: string; stage: string }) {
  return (
    <div className="panel max-w-xl p-5">
      <h1 className="text-[15px] font-semibold text-white/90">{title}</h1>
      <p className="mt-1 text-white/50">This page arrives in stage {stage}.</p>
    </div>
  );
}
