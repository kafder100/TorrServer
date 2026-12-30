import { Button, Dialog, DialogActions, DialogContent, DialogContentText, DialogTitle } from '@material-ui/core'
import { useTranslation } from 'react-i18next'

export default function FileInUseDialog({ open, onCancel, onConfirm }) {
  const { t } = useTranslation()

  return (
    <Dialog open={open} onClose={onCancel}>
      <DialogTitle>{t('FileInUseTitle')}</DialogTitle>
      <DialogContent>
        <DialogContentText>{t('FileInUseMessage')}</DialogContentText>
      </DialogContent>
      <DialogActions>
        <Button variant='outlined' onClick={onCancel} color='primary'>
          {t('Cancel')}
        </Button>
        <Button variant='contained' onClick={onConfirm} color='secondary' autoFocus>
          {t('Delete')}
        </Button>
      </DialogActions>
    </Dialog>
  )
}
