import axios from 'axios'
import { useCallback, useEffect, useState } from 'react'
import { downloadsHost } from 'utils/Hosts'

const POLL_INTERVAL = 1500

export default function useDownloadStatus(hash) {
  const [status, setStatus] = useState(null)
  const [error, setError] = useState(null)

  useEffect(() => {
    if (!hash) return undefined
    let active = true
    let timer

    const poll = () => {
      axios
        .get(`${downloadsHost()}/${encodeURIComponent(hash)}`)
        .then(({ data }) => {
          if (active) setStatus(data)
        })
        .catch(err => {
          if (active && err?.response?.status === 404) setStatus(null)
        })
        .finally(() => {
          if (active) timer = setTimeout(poll, POLL_INTERVAL)
        })
    }

    poll()
    return () => {
      active = false
      clearTimeout(timer)
    }
  }, [hash])

  const refresh = useCallback(() => {
    if (!hash) return Promise.resolve(null)
    return axios
      .get(`${downloadsHost()}/${encodeURIComponent(hash)}`)
      .then(({ data }) => {
        setStatus(data)
        return data
      })
      .catch(err => {
        if (err?.response?.status === 404) {
          setStatus(null)
          return null
        }
        setError(err)
        return null
      })
  }, [hash])

  const start = useCallback(
    index => {
      setError(null)
      return axios
        .post(downloadsHost(), { action: 'start', hash, index })
        .then(({ data }) => {
          setStatus(data)
          return data
        })
        .catch(err => {
          setError(err)
          return null
        })
    },
    [hash],
  )

  const cancel = useCallback(() => {
    setError(null)
    return axios
      .post(downloadsHost(), { action: 'cancel', hash })
      .then(() => {
        setStatus(null)
        return refresh()
      })
      .catch(err => {
        if (err?.response?.status === 404) {
          setStatus(null)
          return null
        }
        setError(err)
        return null
      })
  }, [hash, refresh])

  const stop = useCallback(
    index => {
      setError(null)
      return axios
        .post(downloadsHost(), { action: 'stop', hash, index })
        .then(({ data }) => {
          setStatus(data)
          return data
        })
        .catch(err => {
          setError(err)
          return null
        })
    },
    [hash],
  )

  const removeFile = useCallback(
    index => {
      setError(null)
      return axios
        .post(downloadsHost(), { action: 'remove', hash, index })
        .then(({ data }) => {
          setStatus(data ?? null)
          return data
        })
        .catch(err => {
          if (err?.response?.status === 404) {
            setStatus(null)
            return null
          }
          setError(err)
          return null
        })
    },
    [hash],
  )

  const pause = useCallback(() => {
    setError(null)
    return axios
      .post(downloadsHost(), { action: 'pause', hash })
      .then(({ data }) => {
        setStatus(data)
        return data
      })
      .catch(err => {
        setError(err)
        return null
      })
  }, [hash])

  const pauseFile = useCallback(
    index => {
      setError(null)
      return axios
        .post(downloadsHost(), { action: 'pause_file', hash, index })
        .then(({ data }) => {
          setStatus(data)
          return data
        })
        .catch(err => {
          setError(err)
          return null
        })
    },
    [hash],
  )

  return { status, error, start, cancel, stop, removeFile, pause, pauseFile, refresh }
}
