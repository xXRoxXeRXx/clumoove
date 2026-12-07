export function commonParentPath(paths: string[] | undefined): string {
  if (!paths?.length) return '/';
  const parents = paths.map((value) => value.split('/').filter(Boolean).slice(0, -1));
  const shared = [...parents[0]];
  for (const candidate of parents.slice(1)) {
    let index = 0;
    while (index < shared.length && index < candidate.length && shared[index] === candidate[index]) index++;
    shared.length = index;
  }
  return shared.length ? `/${shared.join('/')}` : '/';
}
