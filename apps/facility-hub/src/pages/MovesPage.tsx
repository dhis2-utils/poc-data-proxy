import { useConfig } from '@dhis2/app-runtime'
import i18n from '@dhis2/d2-i18n'
import {
    Button,
    ButtonStrip,
    CircularLoader,
    DataTable,
    DataTableBody,
    DataTableCell,
    DataTableColumnHeader,
    DataTableHead,
    DataTableRow,
    InputField,
    Modal,
    ModalActions,
    ModalContent,
    ModalTitle,
    NoticeBox,
} from '@dhis2/ui'
import React, { useMemo, useState } from 'react'
import styles from './Pages.module.css'
import { ManagersOnly } from '@/components/hub/ManagersOnly'
import { fromBase64 } from '@/hubaccount/approve'
import { checkAddress, moveCode, normalizeAddress } from '@/hubaccount/codes'
import { csvText, when } from '@/hubs/format'
import {
    CentralMove,
    useAdminEntry,
    useHubs,
    useMoveKeys,
    place,
} from '@/hubs/useHubs'

type Move = Partial<CentralMove>

const sameMove = (a?: Move | null, b?: Move | null) =>
    (a?.url ?? '') === (b?.url ?? '') && (a?.from ?? '') === (b?.from ?? '')

// A planned move: hubs read it from the current central and switch once the old
// address has stopped answering (docs/OPERATIONS.md, "Moving central").
const PlannedMove = () => {
    const { baseUrl } = useConfig()
    // Withdrawn by writing it empty (hubs ignore a move without an address): deleting it
    // would let anyone create it again.
    const {
        value: move,
        isLoading,
        error,
        update: save,
    } = useAdminEntry<Move>('facility-hub-admin', 'central-move')
    const [announcing, setAnnouncing] = useState(false)
    const [url, setUrl] = useState('')
    const [from, setFrom] = useState('')
    // A move announced moves every hub: asked again first.
    const [confirming, setConfirming] = useState(false)
    if (isLoading) {
        return <CircularLoader small />
    }
    // Writes next, unless another manager changed the move since the page read it: a
    // Withdraw would remove their announcement (review O-32). latest is null where only
    // someone who is no manager wrote: hubs ignore that, and it is replaced.
    const write = (next: Move, onSettled?: () => void) => {
        setAnnouncing(!!next.url)
        save.mutate(
            (latest) => {
                if (latest && !sameMove(latest, move)) {
                    throw new Error(
                        i18n.t(
                            'The planned move was changed meanwhile. Check it and try again.'
                        )
                    )
                }
                return next
            },
            { onSettled }
        )
    }
    const problem = url.trim()
        ? (checkAddress(url) ??
          (normalizeAddress(url).startsWith('http:') &&
          new URL(baseUrl, window.location.href).protocol === 'https:'
              ? i18n.t(
                    'Central runs on https - hubs only move to an https address'
                )
              : null))
        : null
    return (
        <div className={styles.card}>
            <h2 className={styles.subtitle}>{i18n.t('Planned move')}</h2>
            <div className={styles.muted}>
                {i18n.t(
                    "Announce central's new address before a move. Hubs switch to it once this address has stopped answering for an hour, and only if the new one is the same DHIS2."
                )}
            </div>
            {error && (
                <NoticeBox
                    error
                    title={i18n.t('Could not read the planned move')}
                >
                    {error.message}
                </NoticeBox>
            )}
            {move?.url ? (
                <div className={styles.row}>
                    <div>
                        {i18n.t('Announced – {{- url}}', { url: move.url })}
                        {move.from &&
                            ` · ${i18n.t('not before {{- when}}', { when: when(move.from) })}`}
                    </div>
                    <Button
                        small
                        destructive
                        onClick={() => write({})}
                        loading={save.isLoading && !announcing}
                    >
                        {i18n.t('Withdraw')}
                    </Button>
                </div>
            ) : (
                <div className={styles.muted}>
                    {i18n.t('No move announced.')}
                </div>
            )}
            <div className={styles.row}>
                <InputField
                    label={i18n.t('New address')}
                    name="planned"
                    placeholder="https://hmis.example.org"
                    value={url}
                    onChange={({ value }) => setUrl(value ?? '')}
                    error={!!problem}
                    validationText={problem ?? undefined}
                    className={styles.search}
                />
                <InputField
                    label={i18n.t('Not before, your time (optional)')}
                    type="datetime-local"
                    value={from}
                    onChange={({ value }) => setFrom(value ?? '')}
                />
                <Button
                    primary
                    disabled={!url.trim() || !!problem}
                    loading={save.isLoading && announcing}
                    onClick={() => setConfirming(true)}
                >
                    {i18n.t('Announce')}
                </Button>
            </div>
            {confirming && (
                <Modal small onClose={() => setConfirming(false)}>
                    <ModalTitle>{i18n.t('Announce a move')}</ModalTitle>
                    <ModalContent>
                        {i18n.t(
                            'Every hub switches to {{- url}} once this address has stopped answering for an hour, and only if the new one is the same DHIS2.',
                            { url: normalizeAddress(url) }
                        )}
                    </ModalContent>
                    <ModalActions>
                        <ButtonStrip end>
                            <Button onClick={() => setConfirming(false)}>
                                {i18n.t('Cancel')}
                            </Button>
                            <Button
                                primary
                                loading={save.isLoading}
                                onClick={() =>
                                    write(
                                        {
                                            url: normalizeAddress(url),
                                            ...(from && {
                                                from: new Date(
                                                    from
                                                ).toISOString(),
                                            }),
                                        },
                                        () => setConfirming(false)
                                    )
                                }
                            >
                                {i18n.t('Announce')}
                            </Button>
                        </ButtonStrip>
                    </ModalActions>
                </Modal>
            )}
            {save.error && (
                <NoticeBox error title={i18n.t('Not saved')}>
                    {(save.error as Error).message}
                </NoticeBox>
            )}
        </div>
    )
}

// Move codes after an unplanned move: one per hub, for the new address, computed here
// from the hubs' move keys (docs/FACILITY-HUB-APP.md). Nothing is written.
const MoveCodes = () => {
    const { hubs, isLoading, error } = useHubs()
    const [address, setAddress] = useState('')
    const [shown, setShown] = useState('')
    const keys = useMoveKeys(!!shown)
    const problem = address.trim() ? checkAddress(address) : null

    const rows = useMemo(() => {
        if (!shown || !keys.data) {
            return []
        }
        return (hubs ?? [])
            .filter((h) => !h.retired)
            .map((h) => {
                const key = keys.data.get(h.id)
                return {
                    id: h.id,
                    facility:
                        h.orgUnit?.displayName ?? h.registry.facilityName ?? '',
                    district: place(h.orgUnit) ?? '',
                    code: key ? moveCode(fromBase64(key), shown) : '',
                }
            })
            .sort((a, b) => a.facility.localeCompare(b.facility))
    }, [hubs, keys.data, shown])

    const download = () => {
        const text = csvText([
            ['Facility', 'District', 'Hub', 'Address', 'Code'],
            ...rows.map((r) => [
                r.facility,
                r.district,
                r.id,
                normalizeAddress(shown),
                r.code,
            ]),
        ])
        const a = document.createElement('a')
        a.href = URL.createObjectURL(
            new Blob([text], { type: 'text/csv;charset=utf-8' })
        )
        a.download = 'move-codes.csv'
        a.click()
        setTimeout(() => URL.revokeObjectURL(a.href), 10000)
    }

    if (isLoading) {
        return <CircularLoader small />
    }
    return (
        <div className={styles.card}>
            <h2 className={styles.subtitle}>{i18n.t('Move codes')}</h2>
            <div className={styles.muted}>
                {i18n.t(
                    "After an unplanned move, give each facility central's new address and its hub's code. Staff enter both on the hub's page; the hub checks the code itself and moves only to that address."
                )}
            </div>
            {error && (
                <NoticeBox error title={i18n.t('Could not load the hubs')}>
                    {error.message}
                </NoticeBox>
            )}
            <div className={`${styles.row} ${styles.noPrint}`}>
                <InputField
                    label={i18n.t("Central's new address")}
                    placeholder="https://hmis.example.org"
                    value={address}
                    onChange={({ value }) => setAddress(value ?? '')}
                    error={!!problem}
                    validationText={problem ?? undefined}
                    className={styles.search}
                    name="address"
                />
                <Button
                    primary
                    disabled={!address.trim() || !!problem}
                    onClick={() => setShown(address)}
                >
                    {i18n.t('Make codes')}
                </Button>
            </div>
            {keys.isLoading && shown && <CircularLoader small />}
            {keys.error && (
                <NoticeBox error title={i18n.t('Could not read the move keys')}>
                    {(keys.error as Error).message}
                </NoticeBox>
            )}
            {rows.length > 0 && (
                <>
                    <div>
                        {i18n.t('Codes for {{- address}}', {
                            address: normalizeAddress(shown),
                        })}
                    </div>
                    <DataTable>
                        <DataTableHead>
                            <DataTableRow>
                                <DataTableColumnHeader>
                                    {i18n.t('Facility')}
                                </DataTableColumnHeader>
                                <DataTableColumnHeader>
                                    {i18n.t('Hub')}
                                </DataTableColumnHeader>
                                <DataTableColumnHeader>
                                    {i18n.t('Code')}
                                </DataTableColumnHeader>
                            </DataTableRow>
                        </DataTableHead>
                        <DataTableBody>
                            {rows.map((r) => (
                                <DataTableRow key={r.id}>
                                    <DataTableCell>
                                        {r.facility}
                                        <div className={styles.muted}>
                                            {r.district}
                                        </div>
                                    </DataTableCell>
                                    <DataTableCell>{r.id}</DataTableCell>
                                    <DataTableCell>
                                        {r.code ? (
                                            <span
                                                className={styles.code}
                                                data-hub={r.id}
                                            >
                                                {r.code}
                                            </span>
                                        ) : (
                                            <span className={styles.muted}>
                                                {i18n.t(
                                                    'no code – approve first'
                                                )}
                                            </span>
                                        )}
                                    </DataTableCell>
                                </DataTableRow>
                            ))}
                        </DataTableBody>
                    </DataTable>
                    <ButtonStrip className={styles.noPrint}>
                        <Button onClick={() => window.print()}>
                            {i18n.t('Print')}
                        </Button>
                        <Button onClick={download}>
                            {i18n.t('Download CSV')}
                        </Button>
                    </ButtonStrip>
                </>
            )}
        </div>
    )
}

export const MovesPage = () => (
    <ManagersOnly>
        <div className={styles.page}>
            <h1 className={styles.title}>{i18n.t('Central moves')}</h1>
            <PlannedMove />
            <MoveCodes />
        </div>
    </ManagersOnly>
)
