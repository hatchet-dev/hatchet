import { layoutDag } from './dag-layout';
import { expose } from 'comlink';

const api = { layoutDag };

export type DagLayoutWorkerApi = typeof api;

expose(api);
