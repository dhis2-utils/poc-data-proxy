# Facility hub

The facility hub keeps DHIS2 tracker and aggregate data at a facility, serves its clients while the connection to central is down, and sends their changes to central when it is back.

## Refusals

**Refused change**:
A change made through the hub that central refused when the hub sent it.
_Avoid_: rejection, rejected change, failed sync

**Blocked change**:
A change the hub did not send because a change it depends on is a **Refused change**: an enrollment or event under a refused person or enrollment, or a relationship with a refused person at either end. It closes with the change that blocks it.
_Avoid_: child refusal, E5000 change

**Issue**:
The hub's record of one **Refused change** or **Blocked change**, reported to central so that hub managers can see it.
_Avoid_: error, conflict
