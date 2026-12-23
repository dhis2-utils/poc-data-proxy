import i18n from '@dhis2/d2-i18n'
import { signedValue, vouched } from './adminEntry'
import { Api, ApiError, getOrNull } from '@/hubaccount/api'
import { fromBase64, newPassword } from '@/hubaccount/codes'

/** A hub's registry entry (facility-hub-registry/<hub ID>, written at set-up). */
export type Registry = {
    hubId?: string
    facility?: string
    facilityName?: string
    /** active, retired or revoked (a missing status is active). */
    status?: string
    setupBy?: string
    setupAt?: string
    hubVersion?: string
    hubTokenOwner?: string
    accountRequested?: boolean
    account?: unknown
    boxKey?: string
    /** The IDs of the hub's live tokens, shared with the hub managers: never secrets. */
    tokens?: string[]
    revokedBy?: string
    revokedAt?: string
    /** When a revocation was seen through: every token tried, the hub's user disabled. */
    revokeFinishedAt?: string
    /** The status the hub acts on, signed with its move key (approved hubs only). */
    signedStatus?: Record<string, unknown>
    /** The hub that replaced this one, or "reset" (reset on the hub) or "undo". */
    retiredBy?: string
    retiredByUser?: string
    retiredAt?: string
    /** The hubs this one replaced at its set-up. */
    replaces?: string[]
    /** A replacement of this hub that a manager undid. */
    undone?: { by: string; at: string; retiredBy: string }
    [field: string]: unknown
}

const isObject = (v: unknown): v is Record<string, unknown> =>
    v !== null && typeof v === 'object' && !Array.isArray(v)

/**
 * A registry entry as the pages show it: hub owners write the registry, and one field
 * of another type than expected must not take the whole hub list down (review O-39).
 * Such a field is left out. Never written back.
 */
export const cleanRegistry = (v: unknown): Registry => {
    if (!isObject(v)) {
        return {}
    }
    const out: Registry = { ...v }
    for (const k of [
        'hubId',
        'facility',
        'facilityName',
        'status',
        'setupBy',
        'setupAt',
        'hubVersion',
        'hubTokenOwner',
        'boxKey',
        'revokedBy',
        'revokedAt',
        'revokeFinishedAt',
        'retiredBy',
        'retiredByUser',
        'retiredAt',
    ]) {
        if (typeof out[k] !== 'string') {
            delete out[k]
        }
    }
    for (const k of ['tokens', 'replaces']) {
        const list = out[k]
        if (!Array.isArray(list) || list.some((x) => typeof x !== 'string')) {
            delete out[k]
        }
    }
    const undone = out.undone
    if (
        !isObject(undone) ||
        ['by', 'at', 'retiredBy'].some((k) => typeof undone[k] !== 'string')
    ) {
        delete out.undone
    }
    return out
}

/** Whether a hub no longer works for its facility: retired, or its tokens revoked. */
export const retiredEntry = (r: Registry) =>
    r.status === 'retired' || r.status === 'revoked'

/** The hub that replaced this one, if it was retired by a replacement. */
export const replacedBy = (r: Registry): string | undefined =>
    r.status === 'retired' &&
    !!r.retiredBy &&
    r.retiredBy !== 'reset' &&
    r.retiredBy !== 'undo'
        ? r.retiredBy
        : undefined

/**
 * The hub that replaced this one, when a manager began to undo that and the replacing
 * hub is still to be retired (review O-30).
 */
export const undoneBy = (r: Registry): string | undefined =>
    retiredEntry(r) ? undefined : r.undone?.retiredBy || undefined

/** Whether a revocation of this hub was cut short (review O-29). */
export const revokeUnfinished = (r: Registry) =>
    r.status === 'revoked' && !r.revokeFinishedAt

/**
 * The entry of a hub whose tokens a manager revoked (every other field kept). An
 * approved hub acts only on signedStatus, signed with its move key (review R-23); the
 * plain status is for the app and for hubs without one.
 */
export const revokedEntry = (
    r: Registry,
    { by, at, sign }: { by: string; at: string; sign?: Signer }
): Registry => {
    // eslint-disable-next-line @typescript-eslint/no-unused-vars
    const { revokeFinishedAt, ...rest } = r
    return {
        ...rest,
        status: 'revoked',
        revokedBy: by,
        revokedAt: at,
        ...(sign && {
            signedStatus: signStatus({ status: 'revoked', by, at }, r, sign),
        }),
    }
}

type Signer = { hubId: string; moveKey: Uint8Array; now?: Date }

// status signed for the hub, dated after the signed status r holds, if any.
const signStatus = (
    status: Record<string, unknown>,
    r: Registry,
    { hubId, moveKey, now }: Signer
) => {
    const kind = `facility-hub-registry/${hubId}`
    const keys = new Map([[hubId, moveKey]])
    const last = r.signedStatus
    return signedValue(status, kind, {
        keys,
        previous: last && vouched(last, kind, keys) ? last.issued : undefined,
        now,
    })
}

/**
 * Both entries after undoing a replacement (spec 2026-10-20, section 3): the old hub
 * active again, with the replacement kept as history under undone; the replacing hub
 * retired by the undo.
 */
export const undoneEntries = (
    old: Registry,
    replacing: Registry,
    { by, at }: { by: string; at: string }
): { old: Registry; replacing: Registry } => {
    // eslint-disable-next-line @typescript-eslint/no-unused-vars
    const { retiredBy, retiredByUser, retiredAt, ...rest } = old
    return {
        old: {
            ...rest,
            status: 'active',
            undone: { by, at, retiredBy: retiredBy ?? '' },
        },
        replacing: {
            ...replacing,
            status: 'retired',
            retiredBy: 'undo',
            retiredByUser: by,
            retiredAt: at,
        },
    }
}

const entryPath = (id: string) =>
    `/dataStore/facility-hub-registry/${encodeURIComponent(id)}`

const read = async (api: Api, id: string) =>
    (await api.request('GET', entryPath(id))) as Registry

export type RevokeResult = {
    /** Tokens the entry listed. */
    listed: number
    deleted: number
    /** Tokens central would not delete: already gone, or not shared with the managers. */
    failed: string[]
    /**
     * The hub's own DHIS2 user: disabled, given a new random password (disabling was
     * refused), none (the hub has no account of its own) or failed.
     */
    account: 'disabled' | 'password' | 'none' | 'failed'
    /** The hub has an account of its own but no key on central: it was not told. */
    unsigned: boolean
    /** False when something is left to try again. */
    finished: boolean
}

// The hub's move key, or undefined when central holds none for it (a hub not approved,
// or an approval cut short). Throws when central does not say: revoking without the key
// would leave an approved hub that ignores it (review O-29).
const readMoveKey = async (
    api: Api,
    hubId: string
): Promise<Uint8Array | undefined> => {
    try {
        const v = await getOrNull<{ moveKey?: string }>(
            api,
            `/dataStore/facility-hub-keys/${encodeURIComponent(hubId)}`
        )
        const key = fromBase64(v?.moveKey ?? '')
        return key.length === 32 ? key : undefined
    } catch (e) {
        throw new Error(
            i18n.t(
                "Nothing was revoked, because the hub's move key could not be read ({{- error}}). Without it the hub ignores the revocation. Try again, or ask a superuser.",
                { error: (e as Error).message }
            )
        )
    }
}

// Whether central refused one request, and the next may still work: not when the
// connection or the session is gone.
const refusal = (e: unknown): e is ApiError =>
    e instanceof ApiError && e.status !== 401

/**
 * Revokes a hub's tokens (spec 2026-10-20, section 2): marks the entry revoked, signed
 * for the hub when central holds its move key, then deletes each token it lists,
 * then disables the hub's own user, whose password the hub holds. Revoked first, so a
 * hub that syncs meanwhile still reads it with its own token and drops what it holds.
 * Central answers 404 for a token that is gone or not shared with the user: such
 * tokens are counted, not fatal. A hub manager may disable the users of their own org
 * units (checked on 2.42 and 2.43, 11 November 2026). Safe to repeat: revokeFinishedAt
 * is written last, and until then the app offers to finish.
 */
export const revokeTokens = async (
    api: Api,
    hubId: string,
    { by, at }: { by: string; at: string }
): Promise<RevokeResult> => {
    const moveKey = await readMoveKey(api, hubId)
    const entry = await read(api, hubId)
    const again = entry.status === 'revoked'
    await api.request(
        'PUT',
        entryPath(hubId),
        revokedEntry(entry, {
            // Who revoked it first stays.
            by: (again && entry.revokedBy) || by,
            at: (again && entry.revokedAt) || at,
            sign: moveKey && { hubId, moveKey, now: api.now?.() },
        })
    )
    const tokens = Array.isArray(entry.tokens) ? entry.tokens : []
    const failed: string[] = []
    let finished = true
    for (const t of tokens) {
        try {
            await api.request('DELETE', `/apiToken/${encodeURIComponent(t)}`)
        } catch (e) {
            if (!refusal(e)) {
                throw e
            }
            failed.push(t)
            finished &&= e.status === 404
        }
    }
    const account = await disableAccount(api, hubId)
    finished &&= account !== 'failed'
    if (finished) {
        await api.request('PUT', entryPath(hubId), {
            ...(await read(api, hubId)),
            revokeFinishedAt: at,
        })
    }
    return {
        listed: tokens.length,
        deleted: tokens.length - failed.length,
        failed,
        account,
        unsigned: !moveKey && account !== 'none',
        finished,
    }
}

// disableAccount disables the hub's own user (named as the hub), or gives it a new
// random password if disabling is refused. Hub owners write the registry, so its key is
// a hub's ID only if it looks like one: another name may be a colleague's (review O-39).
const disableAccount = async (
    api: Api,
    hubId: string
): Promise<RevokeResult['account']> => {
    if (!hubId.startsWith('hub-')) {
        return 'none'
    }
    try {
        const found = (await api.request(
            'GET',
            `/users?filter=username:eq:${encodeURIComponent(hubId)}&fields=id&paging=false`
        )) as { users?: { id: string }[] }
        const id = found.users?.length === 1 ? found.users[0].id : null
        if (!id) {
            return 'none'
        }
        try {
            await api.request('POST', `/users/${id}/disabled`)
            return 'disabled'
        } catch (e) {
            if (!refusal(e)) {
                throw e
            }
        }
        await api.request(
            'PATCH',
            `/users/${id}`,
            [{ op: 'replace', path: '/password', value: newPassword() }],
            'application/json-patch+json'
        )
        return 'password'
    } catch (e) {
        if (!refusal(e)) {
            throw e
        }
        return 'failed'
    }
}

/**
 * Undoes a mistaken replacement (spec 2026-10-20, section 3). The old hub is made
 * active first: cut short, it leaves the facility two active hubs, not none, and doing
 * it again retires the replacing one (review O-30).
 */
export const undoReplacement = async (
    api: Api,
    oldId: string,
    { by, at }: { by: string; at: string }
) => {
    const old = await read(api, oldId)
    const newId = replacedBy(old) ?? undoneBy(old)
    if (!newId) {
        throw new Error(i18n.t('This hub was not retired by a replacement.'))
    }
    const replacing = await read(api, newId)
    if (retiredEntry(replacing)) {
        throw new Error(
            i18n.t(
                'The hub that replaced this one ({{- id}}) is no longer active, so there is nothing to undo here.',
                { id: newId }
            )
        )
    }
    const next = undoneEntries(old, replacing, { by, at })
    if (replacedBy(old)) {
        await api.request('PUT', entryPath(oldId), next.old)
    }
    await api.request('PUT', entryPath(newId), next.replacing)
}
