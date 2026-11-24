// Which part of a project dialog to show when it opens from a card in the
// chat (a plan to confirm, a topic): the project page's topics, plans or inbox.
import { showProject, Store } from './app'

export type ProjectSection = 'topics' | 'plans' | 'inbox'

export interface ProjectFocus {
  project: string
  section: ProjectSection | ''
  topic: string
  plan: string
}

export const focus = new Store<ProjectFocus>({ project: '', section: '', topic: '', plan: '' })
export const useFocus = () => focus.use()

/** Opens a project at a section, topic or plan. */
export function openProjectAt(project: string, section: ProjectSection, ids: { topic?: string; plan?: string } = {}) {
  Object.assign(focus.state, { project, section, topic: ids.topic ?? '', plan: ids.plan ?? '' })
  focus.emit()
  showProject(project)
}
