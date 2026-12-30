import { streamHost } from 'utils/Hosts'
import isEqual from 'lodash/isEqual'
import { humanizeSize, detectStandaloneApp, isMacOS, isAppleDevice } from 'utils/Utils'
import ptt from 'parse-torrent-title'
import { Button, CircularProgress, IconButton } from '@material-ui/core'
import CheckCircleOutlineIcon from '@material-ui/icons/CheckCircleOutline'
import DeleteOutlineIcon from '@material-ui/icons/DeleteOutline'
import PauseCircleOutlineIcon from '@material-ui/icons/PauseCircleOutline'
import PlayArrowIcon from '@material-ui/icons/PlayArrow'
import StopIcon from '@material-ui/icons/Stop'
import CopyToClipboard from 'react-copy-to-clipboard'
import { useTranslation } from 'react-i18next'
import {
  gstreamerHeartbeatUrl,
  gstreamerMasterUrl,
  shouldUseGStreamerPlayer,
  useGStreamerRuntime,
} from 'utils/GStreamer'
import { externalLink, useExternalMediaBase } from 'utils/MediaBase'

import VideoPlayer from '../../VideoPlayer'
import FileInUseDialog from '../FileInUseDialog'
import useDownloadStatus from '../useDownloadStatus'
import { TableStyle, ShortTableWrapper, ShortTable, DownloadStatusBar } from './style'

const { memo, useState } = require('react')

// russian episode detection support
ptt.addHandler('episode', /(\d{1,4})[- |. ]серия|серия[- |. ](\d{1,4})/i, {
  type: 'integer',
})
ptt.addHandler('season', /sezon[- |. ](\d{1,3})|(\d{1,3})[- |. ]sezon/i, {
  type: 'integer',
})
ptt.addHandler('season', /сезон[- |. ](\d{1,3})|(\d{1,3})[- |. ]сезон/i, {
  type: 'integer',
})

const Table = memo(
  ({ playableFileList, viewedFileList, selectedSeason, seasonAmount, hash }) => {
    const { t } = useTranslation()
    const [unsupportedPlayers, setUnsupportedPlayers] = useState({})
    // file id awaiting in-use delete confirmation
    const [deleteTarget, setDeleteTarget] = useState(null)
    const { status, start, cancel, stop, removeFile, pause, pauseFile } = useDownloadStatus(hash)
    const fileStatus = new Map((status?.files || []).map(file => [file.id, file]))
    const isDownloading = status?.state === 'queued' || status?.state === 'downloading'
    const downloadPercent = status?.total > 0 ? Math.min(100, Math.round((status.downloaded / status.total) * 100)) : 0
    const gstRuntime = useGStreamerRuntime()
    const mediaBase = useExternalMediaBase()
    const preloadBuffer = fileId => fetch(`${streamHost()}?link=${hash}&index=${fileId}&preload`)
    const getFileLink = (path, id) =>
      `${streamHost()}/${encodeURIComponent(path.split('\\').pop().split('/').pop())}?link=${hash}&index=${id}&play`
    const getPlayer = (path, id) => {
      const hls = shouldUseGStreamerPlayer(path, gstRuntime)
      return {
        key: `${id}:${hls ? 'gst' : 'stream'}`,
        src: hls ? gstreamerMasterUrl(hash, id) : getFileLink(path, id),
        hls,
        heartbeatSrc: hls ? gstreamerHeartbeatUrl(hash) : '',
      }
    }
    const markPlayerUnsupported = key => {
      setUnsupportedPlayers(current => ({ ...current, [key]: true }))
    }
    const fileHasEpisodeText = !!playableFileList?.find(({ path }) => ptt.parse(path).episode)
    const fileHasSeasonText = !!playableFileList?.find(({ path }) => ptt.parse(path).season)
    const fileHasResolutionText = !!playableFileList?.find(({ path }) => ptt.parse(path).resolution)

    // if files in list is more then 1 and no season text detected by ptt.parse, show full name
    const shouldDisplayFullFileName = playableFileList?.length > 1 && !fileHasEpisodeText

    const isVlcUsed = JSON.parse(localStorage.getItem('isVlcUsed')) ?? false
    const isInfuseUsed = JSON.parse(localStorage.getItem('isInfuseUsed')) ?? false
    const isSenPlayerUsed = JSON.parse(localStorage.getItem('isSenPlayerUsed')) ?? false
    const isIinaUsed = JSON.parse(localStorage.getItem('isIinaUsed')) ?? false
    const isMoventoUsed = JSON.parse(localStorage.getItem('isMoventoUsed')) ?? false
    const isStandalone = detectStandaloneApp()
    const isMac = isMacOS()
    const isApple = isAppleDevice()
    const shouldShowOpenLink =
      !isStandalone ||
      (!(isApple && isInfuseUsed) &&
        !(isApple && isSenPlayerUsed) &&
        !(isApple && isMoventoUsed) &&
        !isVlcUsed &&
        !(isMac && isIinaUsed))

    const renderDownloadAction = id => {
      const fileState = fileStatus.get(id)
      const requestDelete = () => (fileState?.in_use ? setDeleteTarget(id) : removeFile(id))
      const deleteButton = (
        <IconButton size='small' title={t('DeleteFile')} aria-label={t('DeleteFile')} onClick={requestDelete}>
          <DeleteOutlineIcon />
        </IconButton>
      )
      if (fileState?.complete) {
        return (
          <>
            <span title={t('Downloaded')} style={{ display: 'inline-flex', alignItems: 'center' }}>
              <CheckCircleOutlineIcon style={{ color: '#4caf50' }} />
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
            <span
              title={`${t('Downloading')}: ${percent}%`}
              style={{ display: 'inline-flex', alignItems: 'center', gap: 4 }}
            >
              <CircularProgress size={18} variant='determinate' value={percent} />
              <span>{percent}%</span>
            </span>
            <IconButton
              size='small'
              title={t('PauseDownload')}
              aria-label={t('PauseDownload')}
              onClick={() => pauseFile(id)}
            >
              <PauseCircleOutlineIcon />
            </IconButton>
            <IconButton size='small' title={t('StopDownload')} aria-label={t('StopDownload')} onClick={() => stop(id)}>
              <StopIcon />
            </IconButton>
          </>
        )
      }
      if (fileState && !fileState.complete && fileState.selected && (fileState.paused || !isDownloading)) {
        return (
          <>
            <span title={t('Paused')} style={{ display: 'inline-flex', alignItems: 'center' }}>
              <PauseCircleOutlineIcon />
            </span>
            <IconButton size='small' title={t('Resume')} aria-label={t('Resume')} onClick={() => start(id)}>
              <PlayArrowIcon />
            </IconButton>
            {deleteButton}
          </>
        )
      }
      if (fileState && !fileState.complete && !fileState.selected) {
        return (
          <>
            <Button onClick={() => start(id)} variant='outlined' color='primary' size='small'>
              {t('DownloadToServer')}
            </Button>
            {deleteButton}
          </>
        )
      }
      return (
        <Button onClick={() => start(id)} variant='outlined' color='primary' size='small'>
          {t('DownloadToServer')}
        </Button>
      )
    }

    return !playableFileList?.length ? (
      'No playable files in this torrent'
    ) : (
      <>
        {(isDownloading || status?.state === 'done' || status?.state === 'paused' || status?.state === 'error') && (
          <DownloadStatusBar>
            {isDownloading ? (
              <>
                <span className='download-status-text'>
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
              <span className='download-status-text'>{t('Downloaded')}</span>
            ) : status?.state === 'paused' ? (
              <>
                <span className='download-status-text'>{t('Paused')}</span>
                <Button onClick={() => start(0)} variant='outlined' color='primary' size='small'>
                  {t('ResumeAll')}
                </Button>
              </>
            ) : (
              <span className='download-status-text'>{t('DownloadError')}</span>
            )}
          </DownloadStatusBar>
        )}
        <TableStyle>
          <thead>
            <tr>
              <th style={{ width: '0' }}>{t('Viewed')}</th>
              <th>{t('Name')}</th>
              {fileHasSeasonText && seasonAmount?.length === 1 && <th style={{ width: '0' }}>{t('Season')}</th>}
              {fileHasEpisodeText && <th style={{ width: '0' }}>{t('Episode')}</th>}
              {fileHasResolutionText && <th style={{ width: '0' }}>{t('Resolution')}</th>}
              <th style={{ width: '100px' }}>{t('Size')}</th>
              <th style={{ width: '400px' }}>{t('Actions')}</th>
            </tr>
          </thead>

          <tbody>
            {playableFileList.map(({ id, path, length }) => {
              const { title, resolution, episode, season } = ptt.parse(path)
              const isViewed = viewedFileList?.includes(id)
              const link = getFileLink(path, id)
              const player = getPlayer(path, id)
              const playerSupported = !unsupportedPlayers[player.key]
              const fullLink = externalLink(link, mediaBase)
              const infuseLink = `infuse://x-callback-url/play?url=${encodeURIComponent(fullLink)}`
              const senPlayerLink = `senplayer://x-callback-url/play?url=${encodeURIComponent(fullLink)}`
              const moventoLink = `movento://x-callback-url/play?url=${encodeURIComponent(fullLink)}`
              const iinaLink = `iina://weblink?url=${encodeURIComponent(fullLink)}`

              return (
                (season === selectedSeason || !seasonAmount?.length) && (
                  <tr key={id} className={isViewed ? 'viewed-file-row' : null}>
                    <td data-label='viewed' aria-label='viewed' className={isViewed ? 'viewed-file-indicator' : null} />
                    <td data-label='name'>{shouldDisplayFullFileName ? path : title}</td>
                    {fileHasSeasonText && seasonAmount?.length === 1 && <td data-label='season'>{season}</td>}
                    {fileHasEpisodeText && <td data-label='episode'>{episode}</td>}
                    {fileHasResolutionText && <td data-label='resolution'>{resolution}</td>}
                    <td data-label='size'>{humanizeSize(length)}</td>
                    <td>
                      <div className='button-cell'>
                        <Button onClick={() => preloadBuffer(id)} variant='outlined' color='primary' size='small'>
                          {t('Preload')}
                        </Button>
                        {renderDownloadAction(id)}
                        {isApple && isInfuseUsed && (
                          <a style={{ textDecoration: 'none' }} href={infuseLink}>
                            <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                              {t('Infuse')}
                            </Button>
                          </a>
                        )}
                        {isApple && isSenPlayerUsed && (
                          <a style={{ textDecoration: 'none' }} href={senPlayerLink}>
                            <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                              {t('SenPlayer')}
                            </Button>
                          </a>
                        )}
                        {isApple && isMoventoUsed && (
                          <a style={{ textDecoration: 'none' }} href={moventoLink}>
                            <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                              Movento
                            </Button>
                          </a>
                        )}
                        {isVlcUsed && (
                          <a style={{ textDecoration: 'none' }} href={`vlc://${fullLink}`}>
                            <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                              VLC
                            </Button>
                          </a>
                        )}
                        {isMac && isIinaUsed && (
                          <a style={{ textDecoration: 'none' }} href={iinaLink}>
                            <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                              IINA
                            </Button>
                          </a>
                        )}
                        {playerSupported ? (
                          <VideoPlayer
                            title={title}
                            videoSrc={player.src}
                            downloadSrc={link}
                            hls={player.hls}
                            heartbeatSrc={player.heartbeatSrc}
                            onNotSupported={() => markPlayerUnsupported(player.key)}
                          />
                        ) : (
                          shouldShowOpenLink && (
                            <a style={{ textDecoration: 'none' }} href={link} target='_blank' rel='noreferrer'>
                              <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                                {t('OpenLink')}
                              </Button>
                            </a>
                          )
                        )}
                        <CopyToClipboard text={fullLink}>
                          <Button variant='outlined' color='primary' size='small'>
                            {t('CopyLink')}
                          </Button>
                        </CopyToClipboard>
                        {playerSupported && shouldShowOpenLink && (
                          <a style={{ textDecoration: 'none' }} href={link} target='_blank' rel='noreferrer'>
                            <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                              {t('OpenLink')}
                            </Button>
                          </a>
                        )}
                      </div>
                    </td>
                  </tr>
                )
              )
            })}
          </tbody>
        </TableStyle>

        <ShortTableWrapper>
          {playableFileList.map(({ id, path, length }) => {
            const { title, resolution, episode, season } = ptt.parse(path)
            const isViewed = viewedFileList?.includes(id)
            const link = getFileLink(path, id)
            const player = getPlayer(path, id)
            const playerSupported = !unsupportedPlayers[player.key]
            const fullLink = externalLink(link, mediaBase)
            const infuseLink = `infuse://x-callback-url/play?url=${encodeURIComponent(fullLink)}`
            const senPlayerLink = `senplayer://x-callback-url/play?url=${encodeURIComponent(fullLink)}`
            const moventoLink = `movento://x-callback-url/play?url=${encodeURIComponent(fullLink)}`
            const iinaLink = `iina://weblink?url=${encodeURIComponent(fullLink)}`

            return (
              (season === selectedSeason || !seasonAmount?.length) && (
                <ShortTable key={id} isViewed={isViewed}>
                  <div className='short-table-name'>{shouldDisplayFullFileName ? path : title}</div>
                  <div className='short-table-data'>
                    {isViewed && (
                      <div className='short-table-field'>
                        <div className='short-table-field-name'>{t('Viewed')}</div>
                        <div className='short-table-field-value'>
                          <div className='short-table-viewed-indicator' />
                        </div>
                      </div>
                    )}
                    {fileHasSeasonText && seasonAmount?.length === 1 && (
                      <div className='short-table-field'>
                        <div className='short-table-field-name'>{t('Season')}</div>
                        <div className='short-table-field-value'>{season}</div>
                      </div>
                    )}
                    {fileHasEpisodeText && (
                      <div className='short-table-field'>
                        <div className='short-table-field-name'>{t('Episode')}</div>
                        <div className='short-table-field-value'>{episode}</div>
                      </div>
                    )}
                    {fileHasResolutionText && (
                      <div className='short-table-field'>
                        <div className='short-table-field-name'>{t('Resolution')}</div>
                        <div className='short-table-field-value'>{resolution}</div>
                      </div>
                    )}
                    <div className='short-table-field'>
                      <div className='short-table-field-name'>{t('Size')}</div>
                      <div className='short-table-field-value'>{humanizeSize(length)}</div>
                    </div>
                  </div>
                  <div className='short-table-buttons'>
                    <Button onClick={() => preloadBuffer(id)} variant='outlined' color='primary' size='small'>
                      {t('Preload')}
                    </Button>
                    {renderDownloadAction(id)}

                    {isApple && isInfuseUsed && (
                      <a style={{ textDecoration: 'none' }} href={infuseLink}>
                        <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                          {t('Infuse')}
                        </Button>
                      </a>
                    )}

                    {isApple && isSenPlayerUsed && (
                      <a style={{ textDecoration: 'none' }} href={senPlayerLink}>
                        <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                          {t('SenPlayer')}
                        </Button>
                      </a>
                    )}

                    {isApple && isMoventoUsed && (
                      <a style={{ textDecoration: 'none' }} href={moventoLink}>
                        <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                          Movento
                        </Button>
                      </a>
                    )}

                    {isVlcUsed && (
                      <a style={{ textDecoration: 'none' }} href={`vlc://${fullLink}`}>
                        <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                          VLC
                        </Button>
                      </a>
                    )}

                    {isMac && isIinaUsed && (
                      <a style={{ textDecoration: 'none' }} href={iinaLink}>
                        <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                          IINA
                        </Button>
                      </a>
                    )}

                    {playerSupported && (
                      <VideoPlayer
                        title={title}
                        videoSrc={player.src}
                        downloadSrc={link}
                        hls={player.hls}
                        heartbeatSrc={player.heartbeatSrc}
                        onNotSupported={() => markPlayerUnsupported(player.key)}
                      />
                    )}

                    {shouldShowOpenLink && (
                      <a style={{ textDecoration: 'none' }} href={link} target='_blank' rel='noreferrer'>
                        <Button style={{ width: '100%' }} variant='outlined' color='primary' size='small'>
                          {t('OpenLink')}
                        </Button>
                      </a>
                    )}

                    <CopyToClipboard text={fullLink}>
                      <Button variant='outlined' color='primary' size='small'>
                        {t('CopyLink')}
                      </Button>
                    </CopyToClipboard>
                  </div>
                </ShortTable>
              )
            )
          })}
        </ShortTableWrapper>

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
  },
  (prev, next) => isEqual(prev, next),
)

export default Table
