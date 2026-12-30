import axios from 'axios'
import { memo } from 'react'
import { playlistTorrHost, torrentsHost, viewedHost } from 'utils/Hosts'
import { CopyToClipboard } from 'react-copy-to-clipboard'
import { Button } from '@material-ui/core'
import ptt from 'parse-torrent-title'
import { useTranslation } from 'react-i18next'

import { SmallLabel, MainSectionButtonGroup, DownloadStatusRow } from './style'
import { SectionSubName } from '../style'
import useDownloadStatus from '../useDownloadStatus'

const TorrentFunctions = memo(({ hash, viewedFileList, playableFileList, name, title, setViewedFileList }) => {
  const { t } = useTranslation()
  const { status, start, cancel, pause } = useDownloadStatus(hash)
  const isDownloading = status?.state === 'queued' || status?.state === 'downloading'
  const downloadPercent = status?.total > 0 ? Math.min(100, Math.round((status.downloaded / status.total) * 100)) : 0
  const latestViewedFileId = viewedFileList?.[viewedFileList?.length - 1]
  const latestViewedFile = playableFileList?.find(({ id }) => id === latestViewedFileId)?.path
  const isOnlyOnePlayableFile = playableFileList?.length === 1
  const latestViewedFileData = latestViewedFile && ptt.parse(latestViewedFile)
  const dropTorrent = () => axios.post(torrentsHost(), { action: 'drop', hash })
  const removeTorrentViews = () =>
    axios.post(viewedHost(), { action: 'rem', hash, file_index: -1 }).then(() => setViewedFileList())
  const fullPlaylistLink = `${playlistTorrHost()}/${encodeURIComponent(name || title || 'file')}.m3u?link=${hash}&m3u`
  const partialPlaylistLink = `${fullPlaylistLink}&fromlast`
  const magnet = `magnet:?xt=urn:btih:${hash}&dn=${encodeURIComponent(name || title)}`

  return (
    <>
      {!isOnlyOnePlayableFile && !!viewedFileList?.length && (
        <>
          <SmallLabel>{t('DownloadPlaylist')}</SmallLabel>
          <SectionSubName mb={10}>
            {t('LatestFilePlayed')}{' '}
            <strong>
              {latestViewedFileData?.title}.
              {latestViewedFileData?.season && (
                <>
                  {' '}
                  {t('Season')}: {latestViewedFileData?.season}. {t('Episode')}: {latestViewedFileData?.episode}.
                </>
              )}
            </strong>
          </SectionSubName>

          <MainSectionButtonGroup>
            <a style={{ textDecoration: 'none' }} href={fullPlaylistLink}>
              <Button style={{ width: '100%' }} variant='contained' color='primary' size='large'>
                {t('Full')}
              </Button>
            </a>

            <a style={{ textDecoration: 'none' }} href={partialPlaylistLink}>
              <Button style={{ width: '100%' }} variant='contained' color='primary' size='large'>
                {t('FromLatestFile')}
              </Button>
            </a>
          </MainSectionButtonGroup>
        </>
      )}
      <SmallLabel mb={10}>{t('TorrentState')}</SmallLabel>
      <MainSectionButtonGroup>
        <Button onClick={() => removeTorrentViews()} variant='contained' color='primary' size='large'>
          {t('RemoveViews')}
        </Button>
        <Button onClick={() => start(0)} variant='contained' color='primary' size='large'>
          {t('DownloadTorrent')}
        </Button>
        <Button onClick={() => dropTorrent()} variant='contained' color='primary' size='large'>
          {t('DropTorrent')}
        </Button>
      </MainSectionButtonGroup>
      {isDownloading && (
        <DownloadStatusRow>
          <span className='download-status-text'>
            {t('Downloading')}: {downloadPercent}%
          </span>
          <Button onClick={pause} variant='contained' color='primary' size='large'>
            {t('PauseDownload')}
          </Button>
          <Button onClick={cancel} variant='contained' color='secondary' size='large'>
            {t('CancelDownload')}
          </Button>
        </DownloadStatusRow>
      )}
      {status?.state === 'paused' && (
        <DownloadStatusRow>
          <span className='download-status-text'>{t('Paused')}</span>
          <Button onClick={() => start(0)} variant='contained' color='primary' size='large'>
            {t('ResumeAll')}
          </Button>
        </DownloadStatusRow>
      )}
      <SmallLabel mb={10}>{t('Info')}</SmallLabel>
      <MainSectionButtonGroup>
        {(isOnlyOnePlayableFile || !viewedFileList?.length) && (
          <a style={{ textDecoration: 'none' }} href={fullPlaylistLink}>
            <Button style={{ width: '100%' }} variant='contained' color='primary' size='large'>
              {t('DownloadPlaylist')}
            </Button>
          </a>
        )}
        <CopyToClipboard text={magnet}>
          <Button variant='contained' color='primary' size='large'>
            {t('CopyHash')}
          </Button>
        </CopyToClipboard>
      </MainSectionButtonGroup>
    </>
  )
})

export default TorrentFunctions
