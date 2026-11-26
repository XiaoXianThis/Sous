// @vitest-environment node
import { readdirSync, readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { join } from 'node:path'
import ts from 'typescript'
import { expect, it } from 'vitest'

const src = fileURLToPath(new URL('..', import.meta.url))
const unsupported = new Set(['alert', 'confirm', 'prompt'])

function sourceFiles(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap(entry => {
    const path = join(dir, entry.name)
    return entry.isDirectory() ? sourceFiles(path) : /(?<!\.test)\.[jt]sx?$/.test(entry.name) ? [path] : []
  })
}

it('does not call WebView-unsupported JavaScript dialogs', () => {
  const violations: string[] = []
  for (const path of sourceFiles(src)) {
    const file = ts.createSourceFile(path, readFileSync(path, 'utf8'), ts.ScriptTarget.Latest, true)
    const visit = (node: ts.Node) => {
      if (ts.isCallExpression(node)) {
        const expr = node.expression
        const name = ts.isIdentifier(expr) ? expr.text : ts.isPropertyAccessExpression(expr) ? expr.name.text :
          ts.isElementAccessExpression(expr) && ts.isStringLiteral(expr.argumentExpression) ? expr.argumentExpression.text : ''
        if (unsupported.has(name)) violations.push(`${path}:${file.getLineAndCharacterOfPosition(node.getStart(file)).line + 1}`)
      }
      ts.forEachChild(node, visit)
    }
    visit(file)
  }
  expect(violations).toEqual([])
})

it('keeps chat colors in shared theme tokens', () => {
  for (const name of ['ChatPanel', 'ChatView', 'BotTimelineMessage', 'BotParts', 'BotThread']) {
    const source = readFileSync(join(src, 'components', `${name}.tsx`), 'utf8')
    expect(source, name).not.toMatch(/#[\da-f]{3,8}\b|\brgb\(/i)
  }
})
