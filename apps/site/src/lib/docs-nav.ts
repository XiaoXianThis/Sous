import { getCollection } from 'astro:content';
import { withBase } from './with-base';

export const REPO_URL = 'https://github.com/XiaoXianThis/Sous';
export const RELEASES_URL = `${REPO_URL}/releases`;
export const SITE_URL = new URL(withBase('/'), import.meta.env.SITE).href;

const groups = [
  { key: 'getting-started', title: '入门', subtitle: '选择工作区、打开桌面工作台并创建第一个手动任务。' },
  { key: 'concepts', title: '概念', subtitle: '理解工作区、主管、任务与执行授权的边界。' },
  { key: 'guides', title: '使用指南', subtitle: '配置第一方 ACP 主管、部署托管预览或试用隔离执行。' },
  { key: 'reference', title: '参考', subtitle: '独立工作区命令行、配置和接口。' },
  { key: 'development', title: '开发', subtitle: '从源码构建、测试和打包 Sous。' },
  { key: 'architecture', title: '架构', subtitle: '本机回环与托管 HTTPS 直连、独立存储和模块边界。' },
  { key: 'faq', title: 'FAQ', subtitle: '桌面登录、无主管模式、执行预览和数据保留。' },
  { key: 'history', title: '历史归档', subtitle: '旧配对运行时已退役。以下仅供查阅历史，不是当前使用或部署指南。' },
] as const;

export type DocGroupKey = (typeof groups)[number]['key'];

export function groupLabel(key: DocGroupKey) {
  return groups.find((group) => group.key === key)?.title ?? key;
}

export async function getDocs() {
  const docs = await getCollection('docs');
  return groups.flatMap(({ key }) => docs.filter((doc) => doc.data.group === key).sort((a, b) => a.data.order - b.data.order));
}

export async function getDocGroups() {
  const docs = await getDocs();
  return groups.map((group, index) => ({
    ...group,
    code: String(index + 1).padStart(2, '0'),
    items: docs.filter((doc) => doc.data.group === group.key).map(({ id, data }) => ({
      slug: id,
      title: data.title,
      description: data.description,
      repoPath: data.sourceDoc,
    })),
  }));
}
