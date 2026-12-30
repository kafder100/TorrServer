import { memo, useMemo, useState } from 'react'
import { Button, CircularProgress, IconButton, Menu, MenuItem } from '@material-ui/core'
import CheckCircleOutlineIcon from '@material-ui/icons/CheckCircleOutline'
import ChevronRightIcon from '@material-ui/icons/ChevronRight'
import DeleteOutlineIcon from '@material-ui/icons/DeleteOutline'
import ExpandMoreIcon from '@material-ui/icons/ExpandMore'
import FileCopyOutlinedIcon from '@material-ui/icons/FileCopyOutlined'
import FolderIcon from '@material-ui/icons/Folder'
import FolderOpenIcon from '@material-ui/icons/FolderOpen'
import GetAppIcon from '@material-ui/icons/GetApp'
import InsertDriveFileOutlinedIcon from '@material-ui/icons/InsertDriveFileOutlined'
import PauseCircleOutlineIcon from '@material-ui/icons/PauseCircleOutline'
import PlayArrowIcon from '@material-ui/icons/PlayArrow'
import SaveAltIcon from '@material-ui/icons/SaveAlt'
import StopIcon from '@material-ui/icons/Stop'
import CopyToClipboard from 'react-copy-to-clipboard'
import { useTranslation } from 'react-i18next'
import { streamHost } from 'utils/Hosts'
import { humanizeSize } from 'utils/Utils'

import FileInUseDialog from '../FileInUseDialog'
import useDownloadStatus from '../useDownloadStatus'
import { TreeRow, TreeToolbar, TreeWrapper } from './style'

const byName = (a, b) => a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: 'base' })

// true when the user has selected text inside the element (e.g. dragged over a name to copy it)
const hasSelectionIn = element => {
  const selection = window.getSelection()
  return !!selection && !selection.isCollapsed && element.contains(selection.anchorNode)
}

const createDir = (name, path) => ({ name, path, dirs: new Map(), files: [], size: 0, count: 0 })

// builds directory tree from the flat file list (file_stats)
const buildTree = files => {
  const root = createDir('', '')

  files.forEach(({ id, path, length }) => {
    const size = length || 0
    const parts = (path || '').split(/[\\/]+/).filter(Boolean)
    const fileName = parts.pop() || String(id)

    let node = root
    node.size += size
    node.count += 1

    parts.forEach(part => {
      if (!node.dirs.has(part)) node.dirs.set(part, createDir(part, `${node.path}/${part}`))
      node = node.dirs.get(part)
      node.size += size
      node.count += 1
    })

    node.files.push({ id, name: fileName, size, path: [...parts, fileName].join('/') })
  })

  return root
}

// by default open first level and every chain of directories which contain nothing but one directory
const collectDefaultOpen = (node, parentOpen, depth, out) => {
  node.dirs.forEach(dir => {
    const open = depth === 0 || (parentOpen && node.dirs.size === 1 && node.files.length === 0)
    if (open) out.add(dir.path)
    collectDefaultOpen(dir, open, depth + 1, out)
  })
  return out
}

const collectDirPaths = (node, out = []) => {
  node.dirs.forEach(dir => {
    out.push(dir.path)
    collectDirPaths(dir, out)
  })
  return out
}

const flattenTree = (node, depth, isOpen, out = []) => {
  ;[...node.dirs.values()].sort(byName).forEach(dir => {
    const open = isOpen(dir)
    out.push({ type: 'dir', key: `d:${dir.path}`, depth, dir, open })
    if (open) flattenTree(dir, depth + 1, isOpen, out)
  })
  ;[...node.files].sort(byName).forEach(file => out.push({ type: 'file', key: `f:${file.id}`, depth, file }))
  return out
}

const AllFiles = memo(({ files, hash }) => {
  const { t } = useTranslation()
  const { status, error, start, cancel, stop, removeFile, pause, pauseFile } = useDownloadStatus(hash)
  // user choices: { [dirPath]: boolean }, everything else is opened/closed by default rules
  const [overrides, setOverrides] = useState({})
  // copy menu: { anchorEl, name, path } of the row it was opened for
  const [menu, setMenu] = useState(null)
  // file id awaiting in-use delete confirmation
  const [deleteTarget, setDeleteTarget] = useState(null)

  const tree = useMemo(() => buildTree(files || []), [files])
  const defaultOpen = useMemo(() => collectDefaultOpen(tree, true, 0, new Set()), [tree])
  const fileStatus = useMemo(() => new Map((status?.files || []).map(file => [file.id, file])), [status])
  const isDownloading = status?.state === 'queued' || status?.state === 'downloading'
  const hasError = !!error || status?.state === 'error'
  const downloadPercent = status?.total > 0 ? Math.min(100, Math.round((status.downloaded / status.total) * 100)) : 0
  const isOpen = dir => overrides[dir.path] ?? defaultOpen.has(dir.path)
  const rows = flattenTree(tree, 0, isOpen)

  const toggleDir = dir =>
    setOverrides(prev => ({ ...prev, [dir.path]: !(prev[dir.path] ?? defaultOpen.has(dir.path)) }))
  const setAll = value => setOverrides(Object.fromEntries(collectDirPaths(tree).map(path => [path, value])))

  const getFileLink = (name, id) => `${streamHost()}/${encodeURIComponent(name)}?link=${hash}&index=${id}&play`

  const closeMenu = () => setMenu(null)
  const openMenu = (e, name, path) => {
    e.stopPropagation()
    setMenu({ anchorEl: e.currentTarget, name, path })
  }

  const copyTitle = `${t('CopyName')} / ${t('CopyPath')}`
  const renderCopyButton = (name, path) => (
    <IconButton size='small' title={copyTitle} aria-label={copyTitle} onClick={e => openMenu(e, name, path)}>
      <FileCopyOutlinedIcon />
    </IconButton>
  )

  const formatSize = size => humanizeSize(size) || `0 ${t('B')}`

  const renderServerDownload = file => {
    const fileState = fileStatus.get(file.id)
    const requestDelete = () => (fileState?.in_use ? setDeleteTarget(file.id) : removeFile(file.id))
    const deleteButton = (
      <IconButton size='small' title={t('DeleteFile')} aria-label={t('DeleteFile')} onClick={requestDelete}>
        <DeleteOutlineIcon />
      </IconButton>
    )
    if (fileState?.complete) {
      return (
        <>
          <span className='tree-download-done' title={t('Downloaded')}>
            <CheckCircleOutlineIcon style={{ opacity: 1 }} />
          </span>
          {deleteButton}
        </>
      )
    }
    if (fileState && isDownloading && fileState.selected && !fileState.paused) {
      const percent =
        fileState.length > 0 ? Math.min(100, Math.round((fileState.downloaded / fileState.length) * 100)) : 0
      return (
        <>
          <span className='tree-download-progress' title={`${t('Downloading')}: ${percent}%`}>
            <CircularProgress size={18} variant='determinate' value={percent} style={{ opacity: 1 }} />
          </span>
          <IconButton
            size='small'
            title={t('PauseDownload')}
            aria-label={t('PauseDownload')}
            onClick={() => pauseFile(file.id)}
          >
            <PauseCircleOutlineIcon />
          </IconButton>
          <IconButton
            size='small'
            title={t('StopDownload')}
            aria-label={t('StopDownload')}
            onClick={() => stop(file.id)}
          >
            <StopIcon />
          </IconButton>
        </>
      )
    }
    if (fileState && !fileState.complete && fileState.selected && (fileState.paused || !isDownloading)) {
      return (
        <>
          <span className='tree-download-paused' title={t('Paused')}>
            <PauseCircleOutlineIcon style={{ opacity: 1 }} />
          </span>
          <IconButton size='small' title={t('Resume')} aria-label={t('Resume')} onClick={() => start(file.id)}>
            <PlayArrowIcon />
          </IconButton>
          {deleteButton}
        </>
      )
    }
    if (fileState && !fileState.complete && !fileState.selected) {
      return (
        <>
          <IconButton
            size='small'
            title={t('DownloadToServer')}
            aria-label={t('DownloadToServer')}
            onClick={() => start(file.id)}
          >
            <SaveAltIcon />
          </IconButton>
          {deleteButton}
        </>
      )
    }
    return (
      <IconButton
        size='small'
        title={t('DownloadToServer')}
        aria-label={t('DownloadToServer')}
        onClick={() => start(file.id)}
      >
        <SaveAltIcon />
      </IconButton>
    )
  }

  if (!files?.length) return null

  return (
    <>
      <TreeToolbar>
        <div className='tree-summary'>
          {files.length} / {formatSize(tree.size)}
        </div>
        <div className='tree-buttons'>
          {isDownloading ? (
            <>
              <span className='tree-download-status'>
                {t('Downloading')}: {downloadPercent}%
              </span>
              <Button onClick={pause} variant='outlined' color='primary' size='small'>
                {t('PauseDownload')}
              </Button>
              <Button onClick={cancel} variant='outlined' color='primary' size='small'>
                {t('CancelDownload')}
              </Button>
            </>
          ) : status?.state === 'done' ? (
            <span className='tree-download-status'>{t('Downloaded')}</span>
          ) : status?.state === 'paused' ? (
            <>
              <span className='tree-download-status'>{t('Paused')}</span>
              <Button onClick={() => start(0)} variant='outlined' color='primary' size='small'>
                {t('ResumeAll')}
              </Button>
            </>
          ) : (
            <>
              {hasError && <span className='tree-download-status'>{t('DownloadError')}</span>}
              <Button onClick={() => start(0)} variant='outlined' color='primary' size='small'>
                {t('DownloadAll')}
              </Button>
            </>
          )}
          {tree.dirs.size > 0 && (
            <>
              <Button onClick={() => setAll(true)} variant='outlined' color='primary' size='small'>
                {t('ExpandAll')}
              </Button>
              <Button onClick={() => setAll(false)} variant='outlined' color='primary' size='small'>
                {t('CollapseAll')}
              </Button>
            </>
          )}
        </div>
      </TreeToolbar>

      <TreeWrapper role='tree'>
        {rows.map(row => {
          const indent = { paddingLeft: 12 + row.depth * 20 }

          if (row.type === 'dir') {
            const { dir, open } = row
            return (
              <TreeRow
                key={row.key}
                isDir
                role='treeitem'
                aria-expanded={open}
                tabIndex={0}
                style={indent}
                onClick={e => {
                  if (!hasSelectionIn(e.currentTarget)) toggleDir(dir)
                }}
                onKeyDown={e => {
                  if (e.target !== e.currentTarget) return
                  if (e.key === 'Enter' || e.key === ' ') {
                    e.preventDefault()
                    toggleDir(dir)
                  }
                }}
              >
                {open ? <ExpandMoreIcon /> : <ChevronRightIcon />}
                {open ? <FolderOpenIcon /> : <FolderIcon />}
                <span className='tree-name' title={dir.name}>
                  {dir.name}
                </span>
                <span className='tree-count'>({dir.count})</span>
                <span className='tree-size'>{formatSize(dir.size)}</span>
                <span className='tree-actions'>
                  <span className='tree-action'>{renderCopyButton(dir.name, dir.path.slice(1))}</span>
                </span>
              </TreeRow>
            )
          }

          const { file } = row
          return (
            <TreeRow key={row.key} role='treeitem' style={{ ...indent, paddingLeft: indent.paddingLeft + 26 }}>
              <InsertDriveFileOutlinedIcon />
              <span className='tree-name' title={file.name}>
                {file.name}
              </span>
              <span className='tree-size'>{formatSize(file.size)}</span>
              <span className='tree-actions'>
                <span className='tree-action'>{renderCopyButton(file.name, file.path)}</span>
                <span className='tree-action'>
                  <IconButton
                    component='a'
                    href={getFileLink(file.name, file.id)}
                    download={file.name}
                    size='small'
                    title={t('Download')}
                    aria-label={t('Download')}
                  >
                    <GetAppIcon />
                  </IconButton>
                </span>
                <span className='tree-action'>{renderServerDownload(file)}</span>
              </span>
            </TreeRow>
          )
        })}
      </TreeWrapper>

      <Menu anchorEl={menu?.anchorEl} open={!!menu} onClose={closeMenu}>
        <CopyToClipboard text={menu?.name ?? ''} onCopy={closeMenu}>
          <MenuItem>{t('CopyName')}</MenuItem>
        </CopyToClipboard>
        <CopyToClipboard text={menu?.path ?? ''} onCopy={closeMenu}>
          <MenuItem>{t('CopyPath')}</MenuItem>
        </CopyToClipboard>
      </Menu>

      <FileInUseDialog
        open={deleteTarget !== null}
        onCancel={() => setDeleteTarget(null)}
        onConfirm={() => {
          removeFile(deleteTarget)
          setDeleteTarget(null)
        }}
      />
    </>
  )
})

export default AllFiles
