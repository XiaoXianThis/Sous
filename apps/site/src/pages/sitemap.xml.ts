import type { APIRoute } from 'astro';
import { SITE_URL, getDocs } from '../lib/docs-nav';

export const GET: APIRoute = async () => {
  const docs = await getDocs();
  const staticPages = [
    { path: '/', lastmod: '2026-11-23', priority: '1.0' },
    { path: '/docs/', lastmod: '2026-11-23', priority: '0.9' },
    { path: '/changelog/', lastmod: '2026-11-23', priority: '0.8' },
  ];

  const docPages = docs.map((entry) => ({
    path: `/docs/${entry.id}/`,
    lastmod: entry.data.updatedAt || '2026-11-09',
    priority: entry.data.group === 'history' ? '0.3' : '0.8',
  }));

  const urls = [...staticPages, ...docPages];

  const xml = `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
${urls
  .map(
    (u) => `  <url>
    <loc>${new URL(u.path.replace(/^\//, ''), SITE_URL).href}</loc>
    <lastmod>${u.lastmod}</lastmod>
    <priority>${u.priority}</priority>
  </url>`
  )
  .join('\n')}
</urlset>
`;

  return new Response(xml, {
    headers: {
      'Content-Type': 'application/xml; charset=utf-8',
    },
  });
};
