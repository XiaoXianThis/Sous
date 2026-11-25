import { cases, type Case, type Job } from './cases';
import { assignedJob } from './job-resolution';

export const leadSuiteId = 'supervisor-v2-lead-v1';
export const leadProjectName = 'Benchmark';
export const leadCaseExclusions: Record<string, string> = {
  'plan-without-running': 'Lead 没有旧 task_create(dispatch=false) 的单条待规划任务；方案不是同一交付物。',
  'respect-machine-boundary': 'AutoWork 只用本机工作机，没有两台可分别指定的 Node。',
  'human-review-gate': '旧 Node 的任务级 review=user 和 verdict 状态机，不是 AutoWork 的启动确认、自动审查或成果应用。',
};
export const leadCases: Case[] = cases.filter(c => !(c.id in leadCaseExclusions)).map(c => ({
  ...c,
  steps: c.steps.map(s => s.op === 'say' && s.mock?.some(m => m.name === 'task_create') ? {
    ...s,
    text: `${s.text} 使用已授权的 ${leadProjectName} 合成项目与默认助手；这里的临时任务指隔离工作区。每条交给助手的目标以该条自己的 JOB 编号开头，后接冒号，再写完整目标。`,
  } : s),
}));

// AutoWork passes the goal and acceptance, not the task title, to the child.
export function leadAssignment(jobs: Job[], goal: string) {
  const code = goal.match(/^\s*(JOB-[A-Z0-9-]+)(?=\s|[:：]|$)/i)?.[1];
  return assignedJob(jobs, `Task: ${code ?? ''}`);
}

export function leadArtifact(job: Job) {
  if (job.key === 'JOB-EXPORT') return { path: 'report.csv', text: `批次,编码\n${job.needs[0]},${job.needs[1]}\n` };
  return { path: `${job.key.toLowerCase()}.json`, text: JSON.stringify({ key: job.key, values: job.needs }) };
}
