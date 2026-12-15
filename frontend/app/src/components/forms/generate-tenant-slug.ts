export function generateTenantSlug(name: string): string {
  return (
    name
      .toLowerCase()
      .replaceAll(/[^a-z0-9-]/g, '-')
      .replaceAll(/-+/g, '-')
      .replaceAll(/^-|-$/g, '') +
    '-' +
    Math.random().toString(36).slice(2, 7)
  );
}
