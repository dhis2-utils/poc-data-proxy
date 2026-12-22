import { Api, ApiError, getOrNull } from '@/hubaccount/api'
import { canonical, fromBase64, instructionCode } from '@/hubaccount/codes'

type Access = { id?: string; access?: string }

type Meta = {
    id: string
    createdBy?: { id?: string }
    sharing?: {
        owner?: string
        public?: string
        users?: Record<string, Access>
        userGroups?: Record<string, Access>
    }
}

type Entry = Record<string, unknown>

/**
 * The move keys the user can read (hub managers and superusers), by hub ID: one for
 * each approved hub.
 */
export const readMoveKeys = async (api: Api) => {
    const res = await getOrNull<{
        entries?: { key: string; value?: { moveKey?: string } }[]
    }>(api, '/dataStore/facility-hub-keys?fields=.&paging=false')
    const keys = new Map<string, Uint8Array>()
    for (const e of res?.entries ?? []) {
        const k = fromBase64(e.value?.moveKey ?? '')
        if (k.length === 32) {
            keys.set(e.key, k)
        }
    }
    return keys
}

// Hubs refuse an instruction dated further ahead of central's clock than this
// (internal/core/instructions.go, issuedAhead).
const issuedAhead = 5 * 60e3

/**
 * The time to date an instruction: now, by central's clock, or just after the one it
 * replaces, so that the hubs do not take it for a replay. One dated further ahead than
 * hubs accept (a manager's fast clock) does not count: no hub took it (review O-31).
 */
const issuedAfter = (previous: unknown, now: Date): string => {
    const last = typeof previous === 'string' ? Date.parse(previous) : NaN
    const next =
        last <= now.getTime() + issuedAhead
            ? Math.max(now.getTime(), last + 1)
            : now.getTime()
    return new Date(next).toISOString()
}

/**
 * value as the hubs take it from the entry kind ("<namespace>/<key>"): with the time
 * it is issued (after previous, the time of the instruction it replaces) and a code for
 * each hub in keys, made with that hub's move key
 * (docs/design/2026-11-11-signed-instructions.md). A hub acts on an entry
 * only with a valid code for itself, no older than the last one it took.
 */
export const signedValue = (
    value: unknown,
    kind: string,
    {
        keys,
        previous,
        now = new Date(),
    }: { keys: Map<string, Uint8Array>; previous?: unknown; now?: Date }
) => {
    // eslint-disable-next-line @typescript-eslint/no-unused-vars
    const { codes, ...rest } = (value ?? {}) as Entry
    const obj = { ...rest, issued: issuedAfter(previous, now) }
    return {
        ...obj,
        codes: Object.fromEntries(
            [...keys].map(([hub, key]) => [
                hub,
                instructionCode(key, hub, { kind, obj }),
            ])
        ),
    }
}

/** Whether v, read from the entry kind, carries a valid code for a hub in keys. */
export const vouched = (
    v: Entry,
    kind: string,
    keys: Map<string, Uint8Array>
): boolean =>
    Object.entries((v.codes ?? {}) as Record<string, string>).some(
        ([hub, code]) =>
            keys.has(hub) &&
            instructionCode(keys.get(hub)!, hub, { kind, obj: v }) === code
    )

/**
 * Whether an entry's owner, who keeps write access whatever the sharing says, may write
 * it: the user, a superuser, or a member of the hub managers group (managers).
 * undefined when the user may not look the owner up.
 */
const ownerTrusted = async (
    api: Api,
    meta: Meta,
    managers?: string
): Promise<boolean | undefined> => {
    const owner = meta.sharing?.owner ?? meta.createdBy?.id
    if (!owner) {
        return false
    }
    const me = (await api.request('GET', '/me?fields=id')) as { id: string }
    if (owner === me.id) {
        return true
    }
    try {
        const u = await getOrNull<{
            userRoles?: { authorities?: string[] }[]
            userGroups?: { id: string }[]
        }>(
            api,
            `/users/${encodeURIComponent(owner)}?fields=userRoles[authorities],userGroups[id]`
        )
        return (
            !!u?.userRoles?.some((r) => r.authorities?.includes('ALL')) ||
            (!!managers && !!u?.userGroups?.some((g) => g.id === managers))
        )
    } catch (e) {
        if (e instanceof ApiError && (e.status === 403 || e.status === 409)) {
            return undefined
        }
        throw e
    }
}

const writes = (a?: Access) => a?.access?.[1] === 'w'

const openToAll = (meta: Meta) => meta.sharing?.public?.[1] !== '-'

/**
 * Whether, apart from its owner and superusers, only the hub managers group (managers)
 * may write an entry. Not only the public counts: whoever may write an entry may also
 * change its sharing, and so keep access for themselves (DefaultAclService.canManage).
 */
const closed = (meta: Meta, managers?: string) =>
    !openToAll(meta) &&
    !Object.values(meta.sharing?.users ?? {}).some(writes) &&
    managersOf(meta).every((g) => g === managers)

/**
 * facility-hub-admin/accounts, or null when someone who is no superuser made it or may
 * write it, and no superuser signed it: naming groups of their own, it would make them
 * hub managers at the superuser's next save (review O-39). A user who may not look its
 * owner up reads a closed one as it is: for them it only decides which pages show.
 */
export const readAccounts = async <T>(api: Api): Promise<T | null> => {
    const kind = 'facility-hub-admin/accounts'
    const v = await getOrNull<Entry>(api, `/dataStore/${kind}`)
    if (!v || Object.keys(v).length === 0) {
        return v as T | null
    }
    const meta = await metaOrNull(api, kind)
    return !meta ||
        (closed(meta) && (await ownerTrusted(api, meta)) !== false) ||
        vouched(v, kind, await readMoveKeys(api))
        ? (v as T)
        : null
}

/**
 * Writes facility-hub-admin/<key> (or <namespace>/<key>: facility-hub-config, the
 * country's settings, is written the same way), which must be writable by administrators only
 * (docs/OPERATIONS.md, "Moving central": a planned move there moves every hub).
 *
 * value may be a function of the entry as central has it now, so that a change does not
 * undo another manager's (review O-32); it may throw to refuse, and nothing is written.
 *
 * An entry owned by a superuser or a hub manager is written in place. Any other owner
 * would keep write access whatever the sharing says, so that entry is deleted and
 * created again. What an entry holds counts only if a manager signed it, or no one else
 * may write it: one whose sharing was cut short is open to everyone. A new entry is
 * public (read and write) until its sharing is set: it is shared as public read only
 * (and read-write for the hub managers), then written again, over anything written
 * meanwhile. The value is signed for every approved hub (signedValue), unless sign is
 * false: then it is written as it is.
 */
export const writeAdminEntry = async <T = unknown>(
    api: Api,
    {
        namespace = 'facility-hub-admin',
        key,
        value,
        managers,
        sign = true,
    }: {
        namespace?: 'facility-hub-admin' | 'facility-hub-config'
        key: string
        value: T | ((latest: T | null) => T)
        managers?: string
        sign?: boolean
    }
): Promise<{ written: T; latest: T | null }> => {
    const kind = `${namespace}/${encodeURIComponent(key)}`
    const path = `/dataStore/${kind}`
    const keys = await readMoveKeys(api)
    const meta = await metaOrNull(api, kind)
    const inPlace = !!meta && !!(await ownerTrusted(api, meta, managers))
    // Read last, just before the write that is based on it.
    const now = meta && (await getOrNull<Entry>(api, path))
    const signed = !!now && vouched(now, kind, keys)
    const latest = (
        (inPlace && closed(meta, managers)) || signed ? now : null
    ) as T | null
    const written =
        typeof value === 'function'
            ? (value as (latest: T | null) => T)(latest)
            : value
    const body = sign
        ? signedValue(written, kind, {
              keys,
              previous: signed ? now.issued : undefined,
              now: api.now?.(),
          })
        : written
    if (!inPlace) {
        if (meta) {
            await api.request('DELETE', path)
        }
        await api.request('POST', path, body)
    }
    if (!inPlace || !protectedFor(meta, managers)) {
        const id = inPlace
            ? meta.id
            : ((await api.request('GET', `${path}/metaData`)) as Meta).id
        await share(api, id, { managers })
    }
    await api.request('PUT', path, body)
    return { written, latest }
}

const managersOf = (meta: Meta) =>
    Object.entries(meta.sharing?.userGroups ?? {})
        .filter(([, g]) => writes(g))
        .map(([id]) => id)

// Whether an entry is shared as share leaves it.
const protectedFor = (meta: Meta, managers?: string) =>
    meta.sharing?.public === 'r-------' &&
    Object.keys(meta.sharing.users ?? {}).length === 0 &&
    Object.keys(meta.sharing.userGroups ?? {}).join() === (managers ?? '') &&
    managersOf(meta).join() === (managers ?? '')

const share = (
    api: Api,
    id: string,
    {
        managers,
        publicAccess = 'r-------',
    }: { managers?: string; publicAccess?: string }
) =>
    api.request(
        'POST',
        `/sharing?type=dataStore&id=${encodeURIComponent(id)}`,
        {
            object: {
                publicAccess,
                userAccesses: [],
                // Writable by the hub managers too.
                userGroupAccesses: managers
                    ? [{ id: managers, access: 'rw------' }]
                    : [],
            },
        }
    )

const metaOrNull = (api: Api, kind: string) =>
    getOrNull<Meta>(api, `/dataStore/${kind}/metaData`)

// The facility-hub-admin entries the hubs trust, each with a value they read as "not
// set". accounts is writable by administrators only.
const empty: Record<string, unknown> = {
    accounts: {},
    'central-move': {},
    release: { version: '', pilotHubs: [], percent: 0 },
    retries: { retries: [] },
}

/** The country's settings (facility-hub-config) the hubs read. */
export const configKeys = [
    'retention',
    'aggregate',
    'tokens',
    'reserved',
    'localReads',
    'metadataReload',
    'overwrites',
]

const kinds = [
    ...Object.keys(empty).map((k) => `facility-hub-admin/${k}`),
    ...configKeys.map((k) => `facility-hub-config/${k}`),
]

/**
 * Creates the facility-hub-admin entries that do not exist yet, protected as
 * writeAdminEntry protects them, with values the hubs read as not set (unsigned:
 * nothing to act on): on 2.42 any user may create a missing key, own it and keep
 * writing it while its public access is read only, and a hub not yet approved reads
 * accounts and release as they are. The settings (facility-hub-config) need no such
 * entry: a hub not yet approved uses the defaults, an approved one takes them signed.
 * An entry still open to everyone (its sharing was cut short) is closed too, and
 * emptied unless a manager signed it: anyone may have written it. accounts, only by a
 * superuser: no one else may write it once closed.
 * Run when a hub manager opens the app. It returns the keys it wrote.
 */
export const ensureAdminEntries = async (
    api: Api,
    managers?: string,
    superuser = false
) => {
    const made: string[] = []
    for (const key of Object.keys(empty)) {
        const meta = await metaOrNull(api, `facility-hub-admin/${key}`)
        if (!meta || (openToAll(meta) && (superuser || key !== 'accounts'))) {
            await writeAdminEntry(api, {
                key,
                value: (latest: unknown) => latest ?? empty[key],
                managers: key === 'accounts' ? undefined : managers,
                sign: false,
            })
            made.push(key)
        }
    }
    return made
}

// Whether v is a value the app created an entry with: nothing to sign.
const unset = (kind: string, v: Entry) =>
    canonical(v) === canonical(empty[kind.replace('facility-hub-admin/', '')])

/**
 * Has an approved hub (hubID) take the settings in force, without waiting for the next
 * save. An entry the app signed before (one with a valid code for another hub) gets its
 * code, content and issued time unchanged. One no hub has a valid code for was saved
 * before the first approval (review O-35): it is signed now, if only superusers and hub
 * managers can have written it; else it is left, since its author cannot be told.
 * accounts is left when the user may not write it (only superusers do): the hub gets
 * its code at the next save by a superuser.
 */
export const addHubCodes = async (
    api: Api,
    hubID: string,
    managers?: string
) => {
    const keys = await readMoveKeys(api)
    const key = keys.get(hubID)
    if (!key) {
        return
    }
    const others = new Map([...keys].filter(([hub]) => hub !== hubID))
    const mayTrust = async (kind: string) => {
        const meta = await metaOrNull(api, kind)
        const group =
            kind === 'facility-hub-admin/accounts' ? undefined : managers
        return (
            !!meta &&
            closed(meta, group) &&
            !!(await ownerTrusted(api, meta, group))
        )
    }
    for (const kind of kinds) {
        const path = `/dataStore/${kind}`
        const v = await getOrNull<Entry>(api, path)
        if (!v || unset(kind, v)) {
            continue
        }
        let body: Entry
        if (vouched(v, kind, others)) {
            const codes = v.codes as Record<string, string>
            body = {
                ...v,
                codes: {
                    ...codes,
                    [hubID]: instructionCode(key, hubID, { kind, obj: v }),
                },
            }
        } else if (!vouched(v, kind, keys) && (await mayTrust(kind))) {
            body = signedValue(v, kind, { keys, now: api.now?.() })
        } else {
            continue
        }
        try {
            await api.request('PUT', path, body)
        } catch (e) {
            if (!(e instanceof ApiError && e.status === 403)) {
                throw e
            }
        }
    }
}

/**
 * The entries not yet shared with the hub managers group (managers): the
 * facility-hub-admin entries (but accounts), the facility-hub-config ones, and the move
 * keys of hubs approved before the group was named, without which a manager cannot sign
 * for those hubs. Superusers only: no one else reads those keys.
 */
export const unsharedEntries = async (api: Api, managers: string) => {
    const all = [
        ...kinds.filter((k) => k !== 'facility-hub-admin/accounts'),
        ...[...(await readMoveKeys(api)).keys()].map(
            (hub) => `facility-hub-keys/${encodeURIComponent(hub)}`
        ),
    ]
    const out: { kind: string; meta: Meta }[] = []
    for (const kind of all) {
        const meta = await metaOrNull(api, kind)
        if (meta && !managersOf(meta).includes(managers)) {
            out.push({ kind, meta })
        }
    }
    return out
}

/**
 * Shares the entries made before a superuser named the hub managers group with it: they
 * are writable by administrators only. Safe to repeat: it shares what is missing
 * (review O-33). One any user may write is left as it is: its value is not to be
 * trusted unseen.
 */
export const shareAdminEntries = async (api: Api, managers: string) => {
    for (const { kind, meta } of await unsharedEntries(api, managers)) {
        if (meta.sharing?.public?.[1] !== 'w') {
            await share(api, meta.id, {
                managers,
                // Move keys are for the managers only.
                ...(kind.startsWith('facility-hub-keys/') && {
                    publicAccess: '--------',
                }),
            })
        }
    }
}

type GroupAccess = { id: string; access: string }
type AccountsGroups = { group: string; managers?: string; owners?: string }

/**
 * Gives the hub owners and hub managers groups metadata read access to the hub accounts
 * group, keeping its other sharing. A hub shares its registry entry with the hub accounts
 * group as whoever set it up, and DHIS2 (2.42) silently drops from a sharing a group the
 * sender cannot see: the hub's own account could then not write its entry. Superusers
 * only.
 */
export const shareAccountsGroup = async (
    api: Api,
    { group, managers, owners }: AccountsGroups
) => {
    const path = `/sharing?type=userGroup&id=${encodeURIComponent(group)}`
    const cur = (await api.request('GET', path)) as {
        object?: {
            publicAccess?: string
            userAccesses?: GroupAccess[]
            userGroupAccesses?: GroupAccess[]
        }
    }
    const o = cur.object ?? {}
    const groups = (o.userGroupAccesses ?? []).map(({ id, access }) => ({
        id,
        access,
    }))
    const missing = [owners, managers].filter(
        (g): g is string => !!g && !groups.some((a) => a.id === g)
    )
    if (missing.length === 0) {
        return
    }
    await api.request('POST', path, {
        object: {
            publicAccess: o.publicAccess ?? '--------',
            externalAccess: false,
            userAccesses: (o.userAccesses ?? []).map(({ id, access }) => ({
                id,
                access,
            })),
            userGroupAccesses: [
                ...groups,
                ...missing.map((id) => ({ id, access: 'r-------' })),
            ],
        },
    })
}
