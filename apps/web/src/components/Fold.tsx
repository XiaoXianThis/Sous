import { useState } from 'react'
import Markdown from './Markdown'

const foldChars = 500
const foldLines = 8

/** Long text stays whole in the DOM; it is only folded visually until expanded. */
export default function Fold({ text, streaming }: { text: string; streaming?: boolean }) {
  const [open, setOpen] = useState(false)
  const long = text.length > foldChars || text.split('\n').length > foldLines
  if (!long) return <Markdown text={text} streaming={streaming} />
  return <div className="bc-fold" data-open={open ? '' : undefined}>
    <div className="bc-fold-body"><Markdown text={text} streaming={streaming} /></div>
    <button type="button" className="bc-fold-toggle bc-fine" aria-expanded={open} onClick={() => setOpen(!open)}>{open ? '收起' : '展开'}</button>
  </div>
}
