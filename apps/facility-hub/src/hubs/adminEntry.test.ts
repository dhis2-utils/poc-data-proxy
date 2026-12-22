/**
 * @jest-environment node
 */
import {
    addHubCodes,
    configKeys,
    ensureAdminEntries,
    readAccounts,
    shareAccountsGroup,
    shareAdminEntries,
    unsharedEntries,
    writeAdminEntry,
} from './adminEntry'
import { toBase64 } from '@/hubaccount/approve'
import { instructionCode } from '@/hubaccount/codes'
import { FakeApi } from '@/hubaccount/fakeApi'

// facility-hub-admin must be writable by administrators only (docs/OPERATIONS.md): a
// planned move there moves every hub. A new dataStore entry is public read and write
// until its sharing is set.
describe('writeAdminEntry', () => {
    it('creates the entry readable by all, writable by no one but administrators', async () => {
        const api = new FakeApi()
        await writeAdminEntry(api, {
            key: 'central-move',
            value: { url: 'https://new.example.org' },
            managers: 'HubGrpMgrs',
        })
        expect(api.entry('facility-hub-admin', 'central-move')).toMatchObject({
            url: 'https://new.example.org',
        })
        expect(api.sharing['meta-facility-hub-admin-central-move']).toEqual({
            object: {
                publicAccess: 'r-------',
                userAccesses: [],
                userGroupAccesses: [{ id: 'HubGrpMgrs', access: 'rw------' }],
            },
        })
    })

    it('restricts an existing entry too', async () => {
        const api = new FakeApi()
        api.store['facility-hub-admin'] = { 'central-move': { url: 'x' } }
        await writeAdminEntry(api, {
            key: 'central-move',
            value: { url: 'https://new.example.org' },
            managers: 'HubGrpMgrs',
        })
        expect(api.entry('facility-hub-admin', 'central-move')).toMatchObject({
            url: 'https://new.example.org',
        })
        expect(
            api.sharing['meta-facility-hub-admin-central-move']
        ).toBeDefined()
    })

    it('takes over an entry someone else created first, who would keep writing it as its owner', async () => {
        const api = new FakeApi()
        api.store['facility-hub-admin'] = {
            'central-move': { url: 'https://evil.example' },
        }
        api.creators['facility-hub-admin/central-move'] = 'SomeoneElse'
        await writeAdminEntry(api, {
            key: 'central-move',
            value: { url: 'https://new.example.org' },
            managers: 'HubGrpMgrs',
        })
        expect(api.creators['facility-hub-admin/central-move']).toBe(api.me)
        expect(api.entry('facility-hub-admin', 'central-move')).toMatchObject({
            url: 'https://new.example.org',
        })
    })
})

// The country's settings (facility-hub-config) are written by managers with the same
// sharing (spec 2026-10-20, section 4).
describe('writeAdminEntry in facility-hub-config', () => {
    it('writes the entry with the same sharing as facility-hub-admin', async () => {
        const api = new FakeApi()
        api.store['facility-hub-config'] = {
            retention: { defaultMonths: 99 },
        }
        api.creators['facility-hub-config/retention'] = 'AHubOwner01'
        await writeAdminEntry(api, {
            namespace: 'facility-hub-config',
            key: 'retention',
            value: { defaultMonths: 12 },
            managers: 'HubGrpMgrs',
        })
        expect(api.entry('facility-hub-config', 'retention')).toMatchObject({
            defaultMonths: 12,
        })
        expect(api.creators['facility-hub-config/retention']).toBe(api.me)
        expect(api.sharing['meta-facility-hub-config-retention']).toEqual({
            object: {
                publicAccess: 'r-------',
                userAccesses: [],
                userGroupAccesses: [{ id: 'HubGrpMgrs', access: 'rw------' }],
            },
        })
        expect(api.store['facility-hub-admin']).toBeUndefined()
    })
})

// On 2.42 any user may create a missing dataStore key, own it, and keep writing it
// while public access is read only: the hub would trust it. A manager opening the app
// creates the missing facility-hub-admin entries first, protected.
describe('ensureAdminEntries', () => {
    const keys = ['accounts', 'central-move', 'release', 'retries']

    it('creates each missing entry, readable by all, writable by the managers', async () => {
        const api = new FakeApi()
        api.store['facility-hub-admin'] = {
            accounts: { group: 'G', role: 'R', managers: 'HubGrpMgrs' },
        }
        api.sharing['meta-facility-hub-admin-accounts'] = {
            object: { publicAccess: 'r-------' },
        }
        expect(await ensureAdminEntries(api, 'HubGrpMgrs')).toEqual([
            'central-move',
            'release',
            'retries',
        ])
        // Not the settings: a hub not yet approved uses the defaults.
        for (const key of configKeys) {
            expect(api.store['facility-hub-config']?.[key]).toBeUndefined()
        }
        for (const key of keys.slice(1)) {
            expect(api.creators[`facility-hub-admin/${key}`]).toBe(api.me)
            expect(api.sharing[`meta-facility-hub-admin-${key}`]).toEqual({
                object: {
                    publicAccess: 'r-------',
                    userAccesses: [],
                    userGroupAccesses: [
                        { id: 'HubGrpMgrs', access: 'rw------' },
                    ],
                },
            })
        }
        // Empty values the hubs and the app read as "not set".
        expect(api.entry('facility-hub-admin', 'central-move')).toEqual({})
        expect(api.entry('facility-hub-admin', 'release')).toEqual({
            version: '',
            pilotHubs: [],
            percent: 0,
        })
        expect(api.entry('facility-hub-admin', 'retries')).toEqual({
            retries: [],
        })
        expect(api.entry('facility-hub-admin', 'accounts')).toEqual({
            group: 'G',
            role: 'R',
            managers: 'HubGrpMgrs',
        })
    })

    it('creates accounts writable by administrators only', async () => {
        const api = new FakeApi()
        await ensureAdminEntries(api, undefined)
        expect(api.entry('facility-hub-admin', 'accounts')).toEqual({})
        expect(api.sharing['meta-facility-hub-admin-accounts']).toEqual({
            object: {
                publicAccess: 'r-------',
                userAccesses: [],
                userGroupAccesses: [],
            },
        })
    })

    it('does nothing when all exist', async () => {
        const api = new FakeApi()
        await ensureAdminEntries(api, 'HubGrpMgrs')
        api.log = []
        expect(await ensureAdminEntries(api, 'HubGrpMgrs')).toEqual([])
        expect(api.log.filter((l) => !l.startsWith('GET '))).toEqual([])
    })
})

// Entries made before the hub managers group was named are writable by
// administrators only: naming the group shares them with it.
describe('shareAdminEntries', () => {
    it('shares the protected entries with the managers, and leaves open ones as they are', async () => {
        const api = new FakeApi()
        await ensureAdminEntries(api, undefined)
        await writeAdminEntry(api, {
            namespace: 'facility-hub-config',
            key: 'retention',
            value: {},
            sign: false,
        }) // a setting saved before the group was named
        api.store['facility-hub-admin'].retries = { retries: [] }
        delete api.sharing['meta-facility-hub-admin-retries'] // open to all
        await shareAdminEntries(api, 'HubGrpMgrs')
        expect(api.sharing['meta-facility-hub-admin-release']).toEqual({
            object: {
                publicAccess: 'r-------',
                userAccesses: [],
                userGroupAccesses: [{ id: 'HubGrpMgrs', access: 'rw------' }],
            },
        })
        expect(api.sharing['meta-facility-hub-admin-retries']).toBeUndefined()
        expect(api.sharing['meta-facility-hub-config-retention']).toEqual(
            api.sharing['meta-facility-hub-admin-release']
        )
        expect(
            (
                api.sharing['meta-facility-hub-admin-accounts'] as {
                    object: { userGroupAccesses: unknown[] }
                }
            ).object.userGroupAccesses
        ).toEqual([])
    })
})

// Every instruction the app writes carries a code for each approved hub, made with its
// move key, which the hub checks (internal/core/instructions.go; the shared vector is
// in codes.test.ts).
describe('signed instructions', () => {
    const keyA = new Uint8Array(32).fill(1)
    const keyB = new Uint8Array(32).fill(2)
    const withKeys = (api: FakeApi, keys: Record<string, Uint8Array>) => {
        api.store['facility-hub-keys'] = Object.fromEntries(
            Object.entries(keys).map(([h, k]) => [h, { moveKey: toBase64(k) }])
        )
    }

    it('signs what it writes for every hub whose move key it reads', async () => {
        const api = new FakeApi()
        withKeys(api, { 'hub-a': keyA, 'hub-b': keyB })
        await writeAdminEntry(api, {
            key: 'release',
            value: { version: '0.3.0', codes: { 'hub-x': 'old' } },
        })
        const v = api.entry('facility-hub-admin', 'release') as {
            issued: string
            codes: Record<string, string>
        }
        expect(Date.parse(v.issued)).not.toBeNaN()
        expect(Object.keys(v.codes).sort()).toEqual(['hub-a', 'hub-b'])
        expect(v.codes['hub-a']).toBe(
            instructionCode(keyA, 'hub-a', {
                kind: 'facility-hub-admin/release',
                obj: v,
            })
        )
        expect(v.codes['hub-b']).toBe(
            instructionCode(keyB, 'hub-b', {
                kind: 'facility-hub-admin/release',
                obj: v,
            })
        )
    })

    it("adds a newly approved hub's code to what it signed before, and to nothing else", async () => {
        const api = new FakeApi()
        withKeys(api, { 'hub-a': keyA })
        await writeAdminEntry(api, { key: 'release', value: { version: '1' } })
        const before = api.entry('facility-hub-admin', 'release') as {
            issued: string
            codes: Record<string, string>
        }
        api.store['facility-hub-admin']['central-move'] = {
            url: 'https://unsigned',
        }
        api.store['facility-hub-config'] = {
            retention: { defaultMonths: 1, codes: { 'hub-a': 'forged' } },
        }
        withKeys(api, { 'hub-a': keyA, 'hub-b': keyB })
        await addHubCodes(api, 'hub-b')
        const after = api.entry('facility-hub-admin', 'release') as {
            issued: string
            codes: Record<string, string>
        }
        expect(after.issued).toBe(before.issued)
        expect(after.codes['hub-a']).toBe(before.codes['hub-a'])
        expect(after.codes['hub-b']).toBe(
            instructionCode(keyB, 'hub-b', {
                kind: 'facility-hub-admin/release',
                obj: after,
            })
        )
        expect(api.entry('facility-hub-admin', 'central-move')).toEqual({
            url: 'https://unsigned',
        })
        expect(api.entry('facility-hub-config', 'retention')).toEqual({
            defaultMonths: 1,
            codes: { 'hub-a': 'forged' },
        })
    })
})

// A hub shares its registry entry with the hub accounts group as whoever set it up, and
// DHIS2 2.42 drops from a sharing a group the sender cannot see.
describe('shareAccountsGroup', () => {
    it('makes the hub accounts group readable by the owners and managers, keeping its sharing', async () => {
        const api = new FakeApi()
        const id = 'HubGrpAccts'
        api.sharing[id] = {
            object: {
                publicAccess: '--------',
                userAccesses: [{ id: 'SomeUser001', access: 'rw------' }],
                userGroupAccesses: [{ id: 'HubGrpMgrs', access: 'r-------' }],
            },
        }
        await shareAccountsGroup(api, {
            group: id,
            managers: 'HubGrpMgrs',
            owners: 'HubGrpOwnr',
        })
        expect(api.sharing[id]).toEqual({
            object: {
                publicAccess: '--------',
                externalAccess: false,
                userAccesses: [{ id: 'SomeUser001', access: 'rw------' }],
                userGroupAccesses: [
                    { id: 'HubGrpMgrs', access: 'r-------' },
                    { id: 'HubGrpOwnr', access: 'r-------' },
                ],
            },
        })
        // Nothing to add: nothing written.
        api.log = []
        await shareAccountsGroup(api, {
            group: id,
            managers: 'HubGrpMgrs',
            owners: 'HubGrpOwnr',
        })
        expect(api.log).toEqual(['GET /sharing'])
    })

    it('shares with neither group while none is named', async () => {
        const api = new FakeApi()
        await shareAccountsGroup(api, { group: 'HubGrpAccts' })
        expect(api.log).toEqual(['GET /sharing'])
    })
})

// Two managers, and entries made by others (reviews O-31, O-32, O-33, O-35, O-39).
describe('entries of several authors', () => {
    const managers = 'HubGrpMgrs'
    const release = 'facility-hub-admin/release'
    const keyA = new Uint8Array(32).fill(1)
    const approved = (...hubs: string[]) => {
        const api = new FakeApi()
        api.addUser('ManagerA001', { groups: [managers] })
        api.addUser('ManagerB001', { groups: [managers] })
        api.addUser('SuperUser01', { authorities: ['ALL'] })
        api.addUser('SomeoneElse')
        api.store['facility-hub-keys'] = Object.fromEntries(
            hubs.map((h) => [h, { moveKey: toBase64(keyA) }])
        )
        return api
    }
    const codeOf = (v: Record<string, unknown>, kind: string, hub: string) =>
        (v.codes as Record<string, string>)[hub] ===
        instructionCode(keyA, hub, { kind, obj: v })

    it.each(['ManagerA001', 'SuperUser01'])(
        "writes over %s's entry in place: a cut link loses nothing",
        async (author) => {
            const api = approved('hub-a')
            api.me = author
            await writeAdminEntry(api, {
                key: 'release',
                value: { version: '1' },
                managers,
            })
            api.me = 'ManagerB001'
            api.log = []
            api.cutNext.add(`PUT /dataStore/${release}`)
            const write = () =>
                writeAdminEntry(api, {
                    key: 'release',
                    value: { version: '2' },
                    managers,
                })
            await expect(write()).rejects.toThrow('Failed to fetch')
            expect(api.entry('facility-hub-admin', 'release')?.version).toBe(
                '1'
            )
            await write()
            expect(api.entry('facility-hub-admin', 'release')?.version).toBe(
                '2'
            )
            expect(api.log.filter((l) => l.startsWith('DELETE'))).toEqual([])
        }
    )

    it('takes the entry of someone no longer a manager over, with the content a manager signed', async () => {
        const api = approved('hub-a')
        api.me = 'ManagerA001'
        await writeAdminEntry(api, {
            key: 'release',
            value: { version: '1' },
            managers,
        })
        api.users.ManagerA001.groups = []
        api.me = 'ManagerB001'
        await writeAdminEntry<Record<string, unknown>>(api, {
            key: 'release',
            value: (latest) => ({ ...latest, percent: 10 }),
            managers,
        })
        expect(api.creators[release]).toBe('ManagerB001')
        expect(api.entry('facility-hub-admin', 'release')).toMatchObject({
            version: '1',
            percent: 10,
        })
    })

    it('does not build on what someone else put in an entry', async () => {
        const api = approved('hub-a')
        api.store['facility-hub-admin'] = {
            retries: { retries: ['planted'], codes: { 'hub-a': 'forged' } },
        }
        api.creators['facility-hub-admin/retries'] = 'SomeoneElse'
        const seen: unknown[] = []
        await writeAdminEntry(api, {
            key: 'retries',
            value: (latest) => {
                seen.push(latest)
                return { retries: [] }
            },
            managers,
        })
        expect(seen).toEqual([null])
        expect(api.creators['facility-hub-admin/retries']).toBe(api.me)
    })

    it("dates an instruction by central's clock, and after the one it replaces", async () => {
        const api = approved('hub-a')
        const write = async (now: string) => {
            api.now = () => new Date(now)
            await writeAdminEntry(api, { key: 'release', value: {}, managers })
            const v = api.entry('facility-hub-admin', 'release')!
            expect(codeOf(v, release, 'hub-a')).toBe(true)
            return v.issued
        }
        expect(await write('2026-12-22T08:03:00.000Z')).toBe(
            '2026-12-22T08:03:00.000Z'
        )
        // A clock three minutes behind the last writer's.
        expect(await write('2026-12-22T08:00:00.000Z')).toBe(
            '2026-12-22T08:03:00.001Z'
        )
        // Hubs took one dated up to five minutes ahead (internal/core/instructions.go,
        // issuedAhead), so the next one comes after it.
        await write('2026-12-22T08:05:00.000Z')
        expect(await write('2026-12-22T08:00:00.000Z')).toBe(
            '2026-12-22T08:05:00.001Z'
        )
        // One further ahead bounds nothing: no hub took it.
        await write('2026-12-22T08:06:00.000Z')
        expect(await write('2026-12-22T08:00:59.000Z')).toBe(
            '2026-12-22T08:00:59.000Z'
        )
        await write('2027-12-22T08:00:00.000Z')
        expect(await write('2026-12-22T08:10:00.000Z')).toBe(
            '2026-12-22T08:10:00.000Z'
        )
    })

    it('signs what was saved before the first approval once a hub is approved', async () => {
        const api = approved()
        await writeAdminEntry(api, {
            namespace: 'facility-hub-config',
            key: 'reserved',
            value: { default: 100 },
            managers,
        })
        await ensureAdminEntries(api, managers)
        for (const hub of ['hub-a', 'hub-b']) {
            api.store['facility-hub-keys'][hub] = { moveKey: toBase64(keyA) }
            await addHubCodes(api, hub, managers)
            const v = api.entry('facility-hub-config', 'reserved')!
            expect(v.default).toBe(100)
            expect(codeOf(v, 'facility-hub-config/reserved', hub)).toBe(true)
        }
        // Nothing in it to act on.
        expect(api.entry('facility-hub-admin', 'release')).not.toHaveProperty(
            'codes'
        )
    })

    it('does not sign, at an approval, what someone else wrote or could write', async () => {
        const api = approved('hub-a')
        await writeAdminEntry(api, {
            namespace: 'facility-hub-config',
            key: 'retention',
            value: { defaultMonths: 1 },
            managers,
            sign: false,
        })
        api.creators['facility-hub-config/retention'] = 'SomeoneElse'
        api.store['facility-hub-config'].tokens = { expiryDays: 7 } // open to all
        await addHubCodes(api, 'hub-a', managers)
        expect(api.store['facility-hub-config']).toEqual({
            retention: { defaultMonths: 1 },
            tokens: { expiryDays: 7 },
        })
    })

    it('shares with the managers what an earlier try left, move keys too', async () => {
        const api = approved('hub-a')
        api.sharing['meta-facility-hub-keys-hub-a'] = {
            object: { publicAccess: '--------', userGroupAccesses: [] },
        }
        await ensureAdminEntries(api, undefined)
        const names = async () =>
            (await unsharedEntries(api, managers)).map((e) => e.kind)
        expect(await names()).toEqual([
            'facility-hub-admin/central-move',
            release,
            'facility-hub-admin/retries',
            'facility-hub-keys/hub-a',
        ])
        api.cutNext.add(`GET /dataStore/${release}/metaData`)
        await expect(shareAdminEntries(api, managers)).rejects.toThrow()
        await shareAdminEntries(api, managers)
        expect(await names()).toEqual([])
        expect(api.sharing['meta-facility-hub-keys-hub-a']).toEqual({
            object: {
                publicAccess: '--------',
                userAccesses: [],
                userGroupAccesses: [{ id: managers, access: 'rw------' }],
            },
        })
    })

    it('reads accounts as not set when no superuser made or signed it', async () => {
        const api = approved('hub-a')
        const planted = { managers: 'TheirGroup' }
        const plant = (v: Record<string, unknown>) => {
            api.store['facility-hub-admin'] = { accounts: v }
        }
        plant(planted)
        api.creators['facility-hub-admin/accounts'] = 'SomeoneElse'
        api.protect('facility-hub-admin', 'accounts')
        expect(await readAccounts(api)).toBeNull()
        plant({ ...planted, codes: { 'hub-a': 'forged' } })
        expect(await readAccounts(api)).toBeNull()
        // A hub manager may not write it either.
        api.creators['facility-hub-admin/accounts'] = 'ManagerA001'
        expect(await readAccounts(api)).toBeNull()
        api.creators['facility-hub-admin/accounts'] = 'SuperUser01'
        expect(await readAccounts(api)).toMatchObject(planted)
        // Someone who may not look users up sees it as it is.
        api.creators['facility-hub-admin/accounts'] = 'SomeoneElse'
        api.failNext['GET /users/SomeoneElse'] = 403
        expect(await readAccounts(api)).toMatchObject(planted)
    })

    // A superuser's entry whose sharing was cut short stays open to everyone, and
    // whoever may write an entry may also share it with themselves.
    const open = {
        'open to all': undefined,
        'shared with someone': {
            object: {
                publicAccess: 'r-------',
                userAccesses: [{ id: 'SomeoneElse', access: 'rw------' }],
            },
        },
        'shared with another group': {
            object: {
                publicAccess: 'r-------',
                userGroupAccesses: [{ id: 'TheirGroup', access: 'rw------' }],
            },
        },
    }
    it.each(Object.entries(open))(
        "does not count what is in a superuser's entry %s",
        async (_name, sharing) => {
            const api = approved('hub-a')
            const put = (key: string, v: unknown) => {
                api.store['facility-hub-admin'] = {
                    ...api.store['facility-hub-admin'],
                    [key]: v,
                }
                api.creators[`facility-hub-admin/${key}`] = 'SuperUser01'
                if (sharing) {
                    api.sharing[`meta-facility-hub-admin-${key}`] = sharing
                }
            }
            put('accounts', { managers: 'TheirGroup' })
            put('retries', { retries: ['planted'] })
            expect(await readAccounts(api)).toBeNull()
            await addHubCodes(api, 'hub-a', managers)
            for (const key of ['accounts', 'retries']) {
                expect(api.entry('facility-hub-admin', key)).not.toHaveProperty(
                    'codes'
                )
                const { latest } = await writeAdminEntry(api, {
                    key,
                    value: {},
                    managers: key === 'accounts' ? undefined : managers,
                })
                expect(latest).toBeNull()
                // Written in place all the same, and closed.
                expect(api.creators[`facility-hub-admin/${key}`]).toBe(
                    'SuperUser01'
                )
                expect(
                    api.sharing[`meta-facility-hub-admin-${key}`]
                ).toMatchObject({
                    object: { publicAccess: 'r-------', userAccesses: [] },
                })
            }
        }
    )

    it('closes an entry left open to all when the app opens, emptied unless signed', async () => {
        const api = approved('hub-a')
        api.me = 'SuperUser01'
        api.cutNext.add('POST /sharing')
        await expect(ensureAdminEntries(api, managers, true)).rejects.toThrow()
        api.store['facility-hub-admin'].accounts = { managers: 'TheirGroup' }
        await writeAdminEntry(api, {
            key: 'release',
            value: { version: '1' },
            managers,
        })
        const signed = api.entry('facility-hub-admin', 'release')
        delete api.sharing['meta-facility-hub-admin-release']

        // Only a superuser may write accounts: a manager leaves it alone.
        api.me = 'ManagerA001'
        await ensureAdminEntries(api, managers)
        expect(api.sharing['meta-facility-hub-admin-accounts']).toBeUndefined()

        api.me = 'SuperUser01'
        expect(await ensureAdminEntries(api, managers, true)).toEqual([
            'accounts',
        ])
        expect(api.entry('facility-hub-admin', 'accounts')).toEqual({})
        expect(api.entry('facility-hub-admin', 'release')).toEqual(signed)
        for (const key of ['accounts', 'release']) {
            expect(api.sharing[`meta-facility-hub-admin-${key}`]).toMatchObject(
                { object: { publicAccess: 'r-------' } }
            )
        }
    })
})
