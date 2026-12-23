/**
 * @jest-environment node
 */
import {
    cleanRegistry,
    revokeTokens,
    revokeUnfinished,
    replacedBy,
    retiredEntry,
    revokedEntry,
    undoReplacement,
    undoneEntries,
} from './registry'
import { toBase64 } from '@/hubaccount/approve'
import { instructionCode } from '@/hubaccount/codes'
import { FakeApi } from '@/hubaccount/fakeApi'

const at = '2026-10-20T12:00:00.000Z'

describe('registry transitions', () => {
    it('revokes, keeping every other field', () => {
        expect(
            revokedEntry(
                { hubId: 'hub-a', facility: 'F1', tokens: ['t1'], x: 1 },
                { by: 'manager', at }
            )
        ).toEqual({
            hubId: 'hub-a',
            facility: 'F1',
            tokens: ['t1'],
            x: 1,
            status: 'revoked',
            revokedBy: 'manager',
            revokedAt: at,
        })
    })

    it('names the replacing hub only for a replacement, not a reset or an undo', () => {
        const r = { status: 'retired', retiredBy: 'hub-new' }
        expect(replacedBy(r)).toBe('hub-new')
        expect(replacedBy({ ...r, retiredBy: 'reset' })).toBeUndefined()
        expect(replacedBy({ ...r, retiredBy: 'undo' })).toBeUndefined()
        expect(replacedBy({ status: 'active', retiredBy: 'hub-new' })).toBe(
            undefined
        )
    })

    it('undoes a replacement: the old hub active with its history, the new one retired', () => {
        const old = {
            hubId: 'hub-old',
            facility: 'F1',
            status: 'retired',
            retiredBy: 'hub-new',
            retiredByUser: 'setter',
            retiredAt: '2026-10-19T00:00:00Z',
        }
        const replacing = {
            hubId: 'hub-new',
            facility: 'F1',
            status: 'active',
            replaces: ['hub-old'],
        }
        expect(undoneEntries(old, replacing, { by: 'manager', at })).toEqual({
            old: {
                hubId: 'hub-old',
                facility: 'F1',
                status: 'active',
                undone: { by: 'manager', at, retiredBy: 'hub-new' },
            },
            replacing: {
                hubId: 'hub-new',
                facility: 'F1',
                status: 'retired',
                replaces: ['hub-old'],
                retiredBy: 'undo',
                retiredByUser: 'manager',
                retiredAt: at,
            },
        })
    })

    it('a hub retired or revoked counts as retired', () => {
        expect(retiredEntry({ status: 'retired' })).toBe(true)
        expect(retiredEntry({ status: 'revoked' })).toBe(true)
        expect(retiredEntry({ status: 'active' })).toBe(false)
        expect(retiredEntry({})).toBe(false)
    })
})

describe('revokeTokens', () => {
    it('deletes each listed token, counts the ones it could not, and marks the hub revoked', async () => {
        const api = new FakeApi()
        api.apiTokens.add('tok1').add('tok3')
        api.store['facility-hub-registry'] = {
            'hub-a': {
                hubId: 'hub-a',
                facility: 'F1',
                status: 'active',
                tokens: ['tok1', 'tok2', 'tok3'],
            },
        }
        const r = await revokeTokens(api, 'hub-a', { by: 'manager', at })
        expect(r).toEqual({
            listed: 3,
            deleted: 2,
            failed: ['tok2'],
            account: 'none',
            unsigned: false,
            finished: true,
        })
        expect([...api.apiTokens]).toEqual([])
        expect(api.entry('facility-hub-registry', 'hub-a')).toEqual({
            hubId: 'hub-a',
            facility: 'F1',
            status: 'revoked',
            tokens: ['tok1', 'tok2', 'tok3'],
            revokedBy: 'manager',
            revokedAt: at,
            revokeFinishedAt: at,
        })
    })

    it('marks a hub without listed tokens revoked too', async () => {
        const api = new FakeApi()
        api.store['facility-hub-registry'] = {
            'hub-a': { hubId: 'hub-a', status: 'active' },
        }
        const r = await revokeTokens(api, 'hub-a', { by: 'manager', at })
        expect(r).toEqual({
            listed: 0,
            deleted: 0,
            failed: [],
            account: 'none',
            unsigned: false,
            finished: true,
        })
        expect(api.entry('facility-hub-registry', 'hub-a')?.status).toBe(
            'revoked'
        )
    })

    it('marks the hub revoked before deleting its tokens, so a hub that syncs meanwhile learns it with its own', async () => {
        const api = new FakeApi()
        api.apiTokens.add('tok1')
        api.store['facility-hub-registry'] = {
            'hub-a': { hubId: 'hub-a', status: 'active', tokens: ['tok1'] },
        }
        await revokeTokens(api, 'hub-a', { by: 'manager', at })
        const put = api.log.findIndex(
            (l) => l.startsWith('PUT') && l.includes('facility-hub-registry')
        )
        const del = api.log.findIndex(
            (l) => l.startsWith('DELETE') && l.includes('apiToken')
        )
        expect(put).toBeGreaterThanOrEqual(0)
        expect(del).toBeGreaterThan(put)
    })
})

describe('undoReplacement', () => {
    const setup = (newStatus = 'active') => {
        const api = new FakeApi()
        api.store['facility-hub-registry'] = {
            'hub-old': {
                hubId: 'hub-old',
                status: 'retired',
                retiredBy: 'hub-new',
                retiredByUser: 'setter',
                retiredAt: '2026-10-19T00:00:00Z',
            },
            'hub-new': {
                hubId: 'hub-new',
                status: newStatus,
                replaces: ['hub-old'],
            },
        }
        return api
    }

    it('makes the old hub active first, then retires the replacing one', async () => {
        const api = setup()
        await undoReplacement(api, 'hub-old', { by: 'manager', at })
        expect(api.log.filter((l) => l.startsWith('PUT'))).toEqual([
            'PUT /dataStore/facility-hub-registry/hub-old',
            'PUT /dataStore/facility-hub-registry/hub-new',
        ])
        expect(api.entry('facility-hub-registry', 'hub-new')).toMatchObject({
            status: 'retired',
            retiredBy: 'undo',
            retiredByUser: 'manager',
        })
        expect(api.entry('facility-hub-registry', 'hub-old')).toEqual({
            hubId: 'hub-old',
            status: 'active',
            undone: { by: 'manager', at, retiredBy: 'hub-new' },
        })
    })

    // Cut between the two writes, a facility must not be left without an active hub
    // (review O-30).
    it.each(['hub-old', 'hub-new'])(
        'keeps an active hub when the write of %s is cut, and can be done again',
        async (id) => {
            const api = setup()
            const status = (hub: string) =>
                api.entry('facility-hub-registry', hub)?.status
            api.cutNext.add(`PUT /dataStore/facility-hub-registry/${id}`)
            await expect(
                undoReplacement(api, 'hub-old', { by: 'manager', at })
            ).rejects.toThrow('Failed to fetch')
            expect([status('hub-old'), status('hub-new')]).toContain('active')
            await undoReplacement(api, 'hub-old', { by: 'manager', at })
            expect(status('hub-old')).toBe('active')
            expect(status('hub-new')).toBe('retired')
            expect(
                api.entry('facility-hub-registry', 'hub-old')?.undone
            ).toEqual({ by: 'manager', at, retiredBy: 'hub-new' })
        }
    )

    it('refuses when the replacing hub is no longer active', async () => {
        const api = setup('revoked')
        await expect(
            undoReplacement(api, 'hub-old', { by: 'manager', at })
        ).rejects.toThrow(/no longer active/)
        expect(api.log.filter((l) => l.startsWith('PUT'))).toEqual([])
    })

    it('refuses a hub not retired by a replacement', async () => {
        const api = setup()
        ;(
            api.store['facility-hub-registry']['hub-old'] as {
                retiredBy: string
            }
        ).retiredBy = 'reset'
        await expect(
            undoReplacement(api, 'hub-old', { by: 'manager', at })
        ).rejects.toThrow(/not retired by a replacement/)
    })
})

// An approved hub takes "revoked" only signed with its move key (review R-23), and the
// hub's own user is disabled, so its password, which the hub holds, opens nothing.
describe('revokeTokens of an approved hub', () => {
    const key = new Uint8Array(32).fill(3)
    const approved = () => {
        const api = new FakeApi()
        api.store['facility-hub-registry'] = {
            'hub-a': { hubId: 'hub-a', status: 'active', tokens: [] },
        }
        api.store['facility-hub-keys'] = { 'hub-a': { moveKey: toBase64(key) } }
        api.users['HubUser0001'] = {
            id: 'HubUser0001',
            username: 'hub-a',
            password: 'p',
            disabled: false,
            organisationUnits: ['F1'],
            dataViewOrganisationUnits: [],
            teiSearchOrganisationUnits: [],
            roles: [],
            groups: [],
        }
        return api
    }

    it('signs the revocation for the hub and disables its user', async () => {
        const api = approved()
        const r = await revokeTokens(api, 'hub-a', { by: 'manager', at })
        const s = api.entry('facility-hub-registry', 'hub-a')
            ?.signedStatus as Record<string, unknown> & {
            codes: Record<string, string>
        }
        expect(s).toMatchObject({ status: 'revoked', by: 'manager', at })
        expect(s.codes['hub-a']).toBe(
            instructionCode(key, 'hub-a', {
                kind: 'facility-hub-registry/hub-a',
                obj: s,
            })
        )
        expect(r.account).toBe('disabled')
        expect(api.users['HubUser0001'].disabled).toBe(true)
    })

    it('gives the user a new password when disabling is refused', async () => {
        const api = approved()
        api.failNext['POST /users/HubUser0001/disabled'] = 403
        const r = await revokeTokens(api, 'hub-a', { by: 'manager', at })
        expect(r.account).toBe('password')
        expect(api.users['HubUser0001'].password).not.toBe('p')
    })

    // Unsigned, the hub ignores it: nothing may look revoked (review O-29).
    it('revokes nothing when the key cannot be read', async () => {
        const api = approved()
        api.failNext['GET /dataStore/facility-hub-keys/hub-a'] = 503
        await expect(
            revokeTokens(api, 'hub-a', { by: 'manager', at })
        ).rejects.toThrow(/Nothing was revoked/)
        expect(api.entry('facility-hub-registry', 'hub-a')?.status).toBe(
            'active'
        )
        expect(api.users['HubUser0001'].disabled).toBe(false)
    })

    it('says when central holds no key for it', async () => {
        const api = approved()
        delete api.store['facility-hub-keys']['hub-a']
        const r = await revokeTokens(api, 'hub-a', { by: 'manager', at })
        expect(r).toMatchObject({ unsigned: true, account: 'disabled' })
    })

    it('is finished by a second run when the first was cut short', async () => {
        const api = approved()
        const entry = () => api.entry('facility-hub-registry', 'hub-a')!
        entry().tokens = ['t1', 't2']
        api.apiTokens.add('t1').add('t2')
        api.cutNext.add('DELETE /apiToken/t2')
        await expect(
            revokeTokens(api, 'hub-a', { by: 'first', at })
        ).rejects.toThrow('Failed to fetch')
        expect(entry().status).toBe('revoked')
        expect(revokeUnfinished(entry())).toBe(true)

        const later = '2026-10-21T12:00:00.000Z'
        const r = await revokeTokens(api, 'hub-a', { by: 'second', at: later })
        expect(r.finished).toBe(true)
        expect([...api.apiTokens]).toEqual([])
        expect(api.users['HubUser0001'].disabled).toBe(true)
        expect(entry()).toMatchObject({ revokedBy: 'first', revokedAt: at })
        expect(revokeUnfinished(entry())).toBe(false)
    })

    it.each([
        ['a token fails for another reason', 'DELETE /apiToken/t1'],
        ['its user cannot be looked up', 'GET /users'],
    ])('is not finished when %s', async (_name, request) => {
        const api = approved()
        api.entry('facility-hub-registry', 'hub-a')!.tokens = ['t1']
        api.failNext[request] = 500
        const r = await revokeTokens(api, 'hub-a', { by: 'manager', at })
        expect(r.finished).toBe(false)
        expect(
            revokeUnfinished(api.entry('facility-hub-registry', 'hub-a')!)
        ).toBe(true)
    })

    // Hub owners write the registry: a key may be a colleague's username, and the
    // hubId in an entry another hub's (review O-39).
    it('leaves a user alone whose name is not a hub ID', async () => {
        const api = new FakeApi()
        api.addUser('District001', { username: 'district_officer' })
        api.store['facility-hub-registry'] = {
            district_officer: { facility: 'F1', status: 'active' },
        }
        const r = await revokeTokens(api, 'district_officer', { by: 'm', at })
        expect(r.account).toBe('none')
        expect(api.users.District001.disabled).toBe(false)
    })

    it('signs for the hub of the entry, whatever hubId the entry names', async () => {
        const api = approved()
        api.entry('facility-hub-registry', 'hub-a')!.hubId = 'hub-x'
        await revokeTokens(api, 'hub-a', { by: 'manager', at })
        const s = api.entry('facility-hub-registry', 'hub-a')!.signedStatus as {
            codes: Record<string, string>
        }
        expect(Object.keys(s.codes)).toEqual(['hub-a'])
    })
})

describe('cleanRegistry', () => {
    it('leaves out fields of another type, and keeps the rest', () => {
        expect(
            cleanRegistry({
                hubId: 'hub-a',
                facilityName: 5,
                facility: { id: 'F1' },
                tokens: 'tok1',
                replaces: ['hub-b'],
                undone: { by: 'x' },
                accountRequested: true,
            })
        ).toEqual({
            hubId: 'hub-a',
            replaces: ['hub-b'],
            accountRequested: true,
        })
        expect(cleanRegistry(null)).toEqual({})
        expect(cleanRegistry('text')).toEqual({})
    })
})
