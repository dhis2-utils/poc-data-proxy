import { Api, ApiError } from './api'

const clone = <T>(v: T): T =>
    v === undefined ? v : JSON.parse(JSON.stringify(v))

type User = {
    id: string
    username: string
    password: string
    disabled: boolean
    organisationUnits: string[]
    dataViewOrganisationUnits: string[]
    teiSearchOrganisationUnits: string[]
    roles: string[]
    groups: string[]
}

type Access = { id: string; access: string }

/**
 * An in-memory central for the approval tests: the endpoints an approval uses, behaving
 * as DHIS2 does (and as internal/fakecentral does for the hub's tests).
 */
export class FakeApi implements Api {
    store: Record<string, Record<string, unknown>> = {}
    sharing: Record<string, unknown> = {}
    users: Record<string, User> = {}
    roleAuthorities: Record<string, string[]> = {}
    log: string[] = []
    // The logged-in user, and who created each entry (its owner).
    me = 'MeUser00001'
    superuser = false
    groups: string[] = []
    creators: Record<string, string> = {}
    // Personal access tokens the logged-in user may delete (their own, or shared).
    apiTokens = new Set<string>()
    // A path whose next request fails with this status (tests of failed steps).
    failNext: Record<string, number> = {}
    // A path whose next request is lost with the connection.
    cutNext = new Set<string>()
    // Central's clock, as useApi reads it from its answers.
    now?: () => Date
    // Run before the second GET of the registry entry (a change meanwhile).
    beforeReread?: () => void
    private registryReads = 0

    /** Adds a user, in groups and with authorities. */
    addUser(
        id: string,
        {
            username = id,
            groups = [],
            authorities = [],
        }: { username?: string; groups?: string[]; authorities?: string[] } = {}
    ) {
        this.roleAuthorities[`role-${id}`] = authorities
        this.users[id] = {
            id,
            username,
            password: 'p',
            disabled: false,
            organisationUnits: ['F1'],
            dataViewOrganisationUnits: [],
            teiSearchOrganisationUnits: [],
            roles: [`role-${id}`],
            groups,
        }
    }

    /** Shares an entry as writeAdminEntry does: read by all, written by managers. */
    protect(ns: string, key: string, managers?: string) {
        this.sharing[`meta-${ns}-${key}`] = {
            object: {
                publicAccess: 'r-------',
                userAccesses: [],
                userGroupAccesses: managers
                    ? [{ id: managers, access: 'rw------' }]
                    : [],
            },
        }
    }

    entry(ns: string, key: string) {
        return this.store[ns]?.[key] as Record<string, unknown> | undefined
    }

    async request(method: string, path: string, body?: unknown) {
        const [p, query = ''] = path.split('?')
        this.log.push(`${method} ${p}`)
        const fail = this.failNext[`${method} ${p}`]
        if (fail) {
            delete this.failNext[`${method} ${p}`]
            throw new ApiError(fail, 'failing as asked')
        }
        if (this.cutNext.delete(`${method} ${p}`)) {
            throw new TypeError('Failed to fetch')
        }
        const list = /^\/dataStore\/([^/]+)$/.exec(p)
        if (list && method === 'GET') {
            // A namespace's entries, as listNamespace asks for them (fields=.).
            const ns = this.store[list[1]]
            if (!ns) {
                throw new ApiError(404, 'not found')
            }
            return {
                entries: Object.entries(ns).map(([key, value]) => ({
                    key,
                    value: clone(value),
                })),
            }
        }
        let m = /^\/dataStore\/([^/]+)\/([^/]+?)(\/metaData)?$/.exec(p)
        if (m) {
            const [, ns, key, meta] = m
            const k = decodeURIComponent(key)
            const has = this.store[ns] && k in this.store[ns]
            if (meta) {
                if (!has) {
                    throw new ApiError(404, 'not found')
                }
                const owner = this.creators[`${ns}/${k}`] ?? this.me
                // Public access as 2.42 reports it: read and write until sharing sets it.
                const shared = this.sharing[`meta-${ns}-${k}`] as
                    | {
                          object: {
                              publicAccess: string
                              userAccesses?: Access[]
                              userGroupAccesses?: Access[]
                          }
                      }
                    | undefined
                return {
                    id: `meta-${ns}-${k}`,
                    createdBy: { id: owner },
                    sharing: {
                        owner,
                        public: shared?.object.publicAccess ?? 'rw------',
                        users: Object.fromEntries(
                            (shared?.object.userAccesses ?? []).map((u) => [
                                u.id,
                                u,
                            ])
                        ),
                        userGroups: Object.fromEntries(
                            (shared?.object.userGroupAccesses ?? []).map(
                                (g) => [g.id, g]
                            )
                        ),
                    },
                }
            }
            switch (method) {
                case 'GET':
                    if (!has) {
                        throw new ApiError(404, 'not found')
                    }
                    if (
                        ns === 'facility-hub-registry' &&
                        ++this.registryReads === 2
                    ) {
                        this.beforeReread?.()
                    }
                    return clone(this.store[ns][k])
                case 'POST':
                    if (has) {
                        throw new ApiError(409, 'exists')
                    }
                    this.store[ns] = {
                        ...this.store[ns],
                        [k]: clone(body),
                    }
                    this.creators[`${ns}/${k}`] = this.me
                    return {}
                case 'PUT':
                    if (!has) {
                        throw new ApiError(404, 'not found')
                    }
                    this.store[ns][k] = clone(body)
                    return {}
                case 'DELETE':
                    if (!has) {
                        throw new ApiError(404, 'not found')
                    }
                    delete this.store[ns][k]
                    delete this.sharing[`meta-${ns}-${k}`]
                    delete this.creators[`${ns}/${k}`]
                    return {}
            }
        }
        m = /^\/apiToken\/(\w+)$/.exec(p)
        if (m && method === 'DELETE') {
            // 404 for a token that is gone or not shared with the user, as on 2.42.
            if (!this.apiTokens.delete(m[1])) {
                throw new ApiError(404, 'not found')
            }
            return {}
        }
        if (p === '/me' && method === 'GET') {
            return {
                id: this.me,
                authorities: this.superuser ? ['ALL'] : [],
                userGroups: this.groups.map((id) => ({ id })),
            }
        }
        if (p === '/sharing' && method === 'GET') {
            return clone(
                this.sharing[new URLSearchParams(query).get('id') ?? ''] ?? {
                    object: {
                        publicAccess: '--------',
                        userAccesses: [],
                        userGroupAccesses: [],
                    },
                }
            )
        }
        if (p === '/sharing' && method === 'POST') {
            this.sharing[new URLSearchParams(query).get('id') ?? ''] = body
            return {}
        }
        m = /^\/userRoles\/(\w+)$/.exec(p)
        if (m && method === 'GET') {
            return { id: m[1], authorities: this.roleAuthorities[m[1]] ?? [] }
        }
        if (p === '/users' && method === 'GET') {
            const name = new URLSearchParams(query)
                .get('filter')
                ?.replace('username:eq:', '')
            const u = Object.values(this.users).find((x) => x.username === name)
            const refs = (ids: string[]) => ids.map((id) => ({ id }))
            return {
                users: u
                    ? [
                          {
                              id: u.id,
                              disabled: u.disabled,
                              organisationUnits: refs(u.organisationUnits),
                              dataViewOrganisationUnits: refs(
                                  u.dataViewOrganisationUnits
                              ),
                              teiSearchOrganisationUnits: refs(
                                  u.teiSearchOrganisationUnits
                              ),
                              userRoles: u.roles.map((id) => ({
                                  id,
                                  authorities: this.roleAuthorities[id] ?? [],
                              })),
                          },
                      ]
                    : [],
            }
        }
        if (p === '/users' && method === 'POST') {
            const b = body as Record<string, unknown>
            const ids = (k: string) =>
                ((b[k] as { id: string }[]) ?? []).map((x) => x.id)
            this.users[b.id as string] = {
                id: b.id as string,
                username: b.username as string,
                password: b.password as string,
                disabled: false,
                organisationUnits: ids('organisationUnits'),
                dataViewOrganisationUnits: ids('dataViewOrganisationUnits'),
                teiSearchOrganisationUnits: ids('teiSearchOrganisationUnits'),
                roles: ids('userRoles'),
                groups: ids('userGroups'),
            }
            return {}
        }
        m = /^\/users\/(\w+)$/.exec(p)
        if (m && method === 'GET') {
            const u = this.users[m[1]]
            if (!u) {
                throw new ApiError(404, 'no such user')
            }
            return {
                userRoles: u.roles.map((id) => ({
                    authorities: this.roleAuthorities[id] ?? [],
                })),
                userGroups: u.groups.map((id) => ({ id })),
            }
        }
        if (m && method === 'PATCH') {
            const u = this.users[m[1]]
            if (!u) {
                throw new ApiError(404, 'no such user')
            }
            for (const op of body as {
                op: string
                path: string
                value: unknown
            }[]) {
                if (op.op === 'replace' && op.path === '/password') {
                    u.password = op.value as string
                }
                if (op.path === '/userGroups') {
                    u.groups = (op.value as { id: string }[]).map((g) => g.id)
                }
            }
            return {}
        }
        m = /^\/users\/(\w+)\/disabled$/.exec(p)
        if (m && method === 'POST') {
            if (!this.users[m[1]]) {
                throw new ApiError(404, 'no such user')
            }
            this.users[m[1]].disabled = true
            return {}
        }
        m = /^\/userGroups\/(\w+)\/users\/(\w+)$/.exec(p)
        if (m && method === 'POST') {
            this.users[m[2]]?.groups.push(m[1])
            return {}
        }
        throw new ApiError(404, `not in the fake: ${method} ${path}`)
    }
}
