/** A saved public share link can be resolved again after its download ticket expires. */
export interface ExtractHistoryEntry {
  source: string
  title: string
  author: string
}

/** Read, append to, or clear the latest 30 works in this browser's IndexedDB. */
export function extractHistory(entry?: ExtractHistoryEntry | 'clear') {
  return new Promise<ExtractHistoryEntry[]>((resolve, reject) => {
    const open = indexedDB.open('afterglow-extract-history', 1)
    open.onupgradeneeded = () => open.result.createObjectStore('history')
    open.onerror = () => reject(open.error)
    open.onsuccess = () => {
      const db = open.result
      const tx = db.transaction('history', entry ? 'readwrite' : 'readonly')
      const store = tx.objectStore('history')
      let recent: ExtractHistoryEntry[] = []
      if (entry === 'clear') {
        store.delete('recent')
      } else {
        const read = store.get('recent')
        read.onsuccess = () => {
          recent = read.result ?? []
          if (entry) {
            recent = [entry, ...recent.filter((item) => item.source !== entry.source)].slice(0, 30)
            store.put(recent, 'recent')
          }
        }
      }
      tx.oncomplete = () => { db.close(); resolve(recent) }
      tx.onabort = () => { db.close(); reject(tx.error) }
    }
  })
}
